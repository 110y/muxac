package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/110y/muxac/internal/agent"
	"github.com/110y/muxac/internal/attach"
	"github.com/110y/muxac/internal/database"
	"github.com/110y/muxac/internal/dblog"
	"github.com/110y/muxac/internal/hook"
	"github.com/110y/muxac/internal/list"
	"github.com/110y/muxac/internal/monitor"
	"github.com/110y/muxac/internal/mux"
	"github.com/110y/muxac/internal/newcmd"
	"github.com/110y/muxac/internal/remove"
	"github.com/110y/muxac/internal/send"
	"github.com/110y/muxac/internal/status"
	"github.com/110y/muxac/internal/version"
	"github.com/110y/muxac/internal/wrap"
)

//go:embed db/migrations/*.sql
var migrationsFS embed.FS

func main() {
	if err := run(); err != nil {
		if code, ok := errors.AsType[exitCodeError](err); ok {
			os.Exit(int(code))
		}
		fmt.Fprintf(os.Stderr, "Error: %s\n", err)
		os.Exit(1)
	}
}

// exitCodeError makes main exit with the given status without printing an
// error, e.g. to pass on the exit status of a command run by `muxac wrap`.
type exitCodeError int

func (e exitCodeError) Error() string {
	return fmt.Sprintf("exit status %d", int(e))
}

// lostServerExit makes main exit with status 1, as tmux does, when the server
// of the attached session went away: the client has told so already.
func lostServerExit(err error) error {
	if errors.Is(err, mux.ErrLostServer) {
		return exitCodeError(1)
	}
	return err
}

func run() error {
	if len(os.Args) < 2 {
		usage()
		return fmt.Errorf("no command specified")
	}

	if os.Args[1] == "--help" || os.Args[1] == "-h" {
		usage()
		return nil
	}

	if os.Args[1] == "version" {
		for _, arg := range os.Args[2:] {
			switch arg {
			case "--help", "-h":
				usageVersion()
				return nil
			default:
				if strings.HasPrefix(arg, "-") {
					return fmt.Errorf("unknown option: %s", arg)
				}
				return fmt.Errorf("unexpected argument: %s", arg)
			}
		}
		fmt.Fprintf(os.Stdout, "%s\n", version.Version)
		return nil
	}

	homeDir := os.Getenv("HOME")
	cacheBase := os.Getenv("XDG_CACHE_HOME")
	if cacheBase == "" {
		cacheBase = filepath.Join(homeDir, ".cache")
	}
	cacheDir := filepath.Join(cacheBase, "muxac")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	migrations, err := fs.Sub(migrationsFS, "db/migrations")
	if err != nil {
		return err
	}

	queries, conn, err := database.Open(ctx, migrations, cacheDir)
	if err != nil {
		return err
	}
	defer conn.Close()

	runner := &mux.Client{}

	switch os.Args[1] {
	case "new":
		name := "default"
		var dir string
		var env []string
		var command string
		detach := false
		args := os.Args[2:]
		for i := 0; i < len(args); i++ {
			switch args[i] {
			case "--help", "-h":
				usageNew()
				return nil
			case "--detach", "-d":
				detach = true
			case "--name":
				if i+1 >= len(args) {
					return fmt.Errorf("--name requires an argument")
				}
				name = args[i+1]
				i++
			case "--dir":
				if i+1 >= len(args) {
					return fmt.Errorf("--dir requires an argument")
				}
				dir = args[i+1]
				i++
			case "--env":
				if i+1 >= len(args) {
					return fmt.Errorf("--env requires a KEY=VALUE argument")
				}
				env = append(env, args[i+1])
				i++
			default:
				if strings.HasPrefix(args[i], "-") {
					return fmt.Errorf("unknown option: %s", args[i])
				}
				if command != "" {
					return fmt.Errorf("unexpected argument: %s", args[i])
				}
				command = args[i]
			}
		}
		if command == "" {
			usage()
			return fmt.Errorf("new requires a command argument")
		}
		var workDir string
		if dir != "" {
			workDir, err = filepath.Abs(dir)
			if err != nil {
				return err
			}
			workDir = filepath.Clean(workDir)
			fi, err := os.Stat(workDir)
			if err != nil {
				return fmt.Errorf("--dir %q: %w", dir, err)
			}
			if !fi.IsDir() {
				return fmt.Errorf("--dir %q is not a directory", dir)
			}
		} else {
			workDir, err = os.Getwd()
			if err != nil {
				return err
			}
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		return lostServerExit(newcmd.Run(ctx, runner, queries, exe, name, workDir, command, env, detach))

	case "attach":
		name := "default"
		var dir string
		args := os.Args[2:]
		for i := 0; i < len(args); i++ {
			switch args[i] {
			case "--help", "-h":
				usageAttach()
				return nil
			case "--name":
				if i+1 >= len(args) {
					return fmt.Errorf("--name requires an argument")
				}
				name = args[i+1]
				i++
			case "--dir":
				if i+1 >= len(args) {
					return fmt.Errorf("--dir requires an argument")
				}
				dir = args[i+1]
				i++
			default:
				if strings.HasPrefix(args[i], "-") {
					return fmt.Errorf("unknown option: %s", args[i])
				}
				return fmt.Errorf("unexpected argument: %s", args[i])
			}
		}
		var workDir string
		if dir != "" {
			workDir, err = filepath.Abs(dir)
			if err != nil {
				return err
			}
		} else {
			workDir, err = os.Getwd()
			if err != nil {
				return err
			}
		}
		return lostServerExit(attach.Run(ctx, runner, name, workDir))

	case "remove":
		name := "default"
		var dir string
		args := os.Args[2:]
		for i := 0; i < len(args); i++ {
			switch args[i] {
			case "--help", "-h":
				usageRemove()
				return nil
			case "--name":
				if i+1 >= len(args) {
					return fmt.Errorf("--name requires an argument")
				}
				name = args[i+1]
				i++
			case "--dir":
				if i+1 >= len(args) {
					return fmt.Errorf("--dir requires an argument")
				}
				dir = args[i+1]
				i++
			default:
				if strings.HasPrefix(args[i], "-") {
					return fmt.Errorf("unknown option: %s", args[i])
				}
				return fmt.Errorf("unexpected argument: %s", args[i])
			}
		}
		var workDir string
		if dir != "" {
			workDir, err = filepath.Abs(dir)
			if err != nil {
				return err
			}
		} else {
			workDir, err = os.Getwd()
			if err != nil {
				return err
			}
		}
		return remove.Run(ctx, runner, queries, name, workDir)

	case "send":
		name := "default"
		var dir string
		var message string
		haveMessage := false
		opts := send.Options{Timeout: time.Minute}
		args := os.Args[2:]
	parseSendArgs:
		for i := 0; i < len(args); i++ {
			switch args[i] {
			case "--help", "-h":
				usageSend()
				return nil
			case "--name":
				if i+1 >= len(args) {
					return fmt.Errorf("--name requires an argument")
				}
				name = args[i+1]
				i++
			case "--dir":
				if i+1 >= len(args) {
					return fmt.Errorf("--dir requires an argument")
				}
				dir = args[i+1]
				i++
			case "--timeout":
				if i+1 >= len(args) {
					return fmt.Errorf("--timeout requires a duration argument")
				}
				d, err := time.ParseDuration(args[i+1])
				if err != nil || d < 0 {
					return fmt.Errorf("--timeout %q: want a duration, such as 30s or 5m", args[i+1])
				}
				opts.Timeout = d
				i++
			case "--no-submit":
				opts.NoSubmit = true
			case "--force":
				opts.Force = true
			case "--":
				if haveMessage || len(args[i+1:]) != 1 {
					return fmt.Errorf("send takes a single message argument")
				}
				message, haveMessage = args[i+1], true
				break parseSendArgs
			default:
				if strings.HasPrefix(args[i], "-") && args[i] != "-" {
					return fmt.Errorf("unknown option: %s", args[i])
				}
				if haveMessage {
					return fmt.Errorf("unexpected argument: %s", args[i])
				}
				message, haveMessage = args[i], true
			}
		}
		if !haveMessage {
			usageSend()
			return fmt.Errorf("send requires a message argument")
		}
		if message == "-" {
			b, err := io.ReadAll(os.Stdin)
			if err != nil {
				return fmt.Errorf("read the message: %w", err)
			}
			message = string(b)
		}
		var workDir string
		if dir != "" {
			workDir, err = filepath.Abs(dir)
			if err != nil {
				return err
			}
		} else {
			workDir, err = os.Getwd()
			if err != nil {
				return err
			}
		}
		return send.Run(ctx, runner, queries, name, workDir, message, opts)

	case "list":
		var opts list.Options
		for _, arg := range os.Args[2:] {
			switch arg {
			case "--help", "-h":
				usageList()
				return nil
			case "--no-header":
				opts.NoHeader = true
			case "--json":
				opts.JSON = true
			default:
				if strings.HasPrefix(arg, "-") {
					return fmt.Errorf("unknown option: %s", arg)
				}
				return fmt.Errorf("unexpected argument: %s", arg)
			}
		}
		// The server of every session deletes the session's row once the
		// session ends; the rows of the sessions whose servers could not, such
		// as killed ones, are deleted here. Sessions are listed anyway if that
		// fails.
		if err := monitor.Prune(ctx, runner, queries); err != nil {
			logger := slog.New(dblog.NewHandler(queries, slog.LevelError))
			logger.ErrorContext(ctx, "prune the rows of ended sessions failed", "error", err)
		}
		return list.Run(ctx, os.Stdout, queries, opts)

	case "hook":
		for _, arg := range os.Args[2:] {
			switch arg {
			case "--help", "-h":
				usageHook()
				return nil
			default:
				if strings.HasPrefix(arg, "-") {
					return fmt.Errorf("unknown option: %s", arg)
				}
				return fmt.Errorf("unexpected argument: %s", arg)
			}
		}
		sessionName := os.Getenv(agent.EnvSessionName)
		if sessionName == "" {
			return nil
		}
		stdinBytes, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		var probe struct {
			Cwd string `json:"cwd"`
		}
		if err := json.Unmarshal(stdinBytes, &probe); err != nil {
			return err
		}
		geminiProjectDir := os.Getenv("GEMINI_PROJECT_DIR")
		claudeProjectDir := os.Getenv("CLAUDE_PROJECT_DIR")
		tool := agent.DetectTool(geminiProjectDir, claudeProjectDir, probe.Cwd)
		if tool == agent.Unknown {
			return nil
		}
		projectDir := agent.ProjectDir(tool, geminiProjectDir, claudeProjectDir, probe.Cwd)
		if projectDir == "" {
			return nil
		}
		return hook.Run(ctx, bytes.NewReader(stdinBytes), runner, queries, sessionName, projectDir, tool)

	case "wrap":
		name := "default"
		var dir string
		var argv []string
		args := os.Args[2:]
	parseWrapArgs:
		for i := 0; i < len(args); i++ {
			switch args[i] {
			case "--help", "-h":
				usageWrap()
				return nil
			case "--name":
				if i+1 >= len(args) {
					return fmt.Errorf("--name requires an argument")
				}
				name = args[i+1]
				i++
			case "--dir":
				if i+1 >= len(args) {
					return fmt.Errorf("--dir requires an argument")
				}
				dir = args[i+1]
				i++
			case "--":
				argv = args[i+1:]
				break parseWrapArgs
			default:
				if strings.HasPrefix(args[i], "-") {
					return fmt.Errorf("unknown option: %s", args[i])
				}
				argv = args[i:]
				break parseWrapArgs
			}
		}
		if len(argv) == 0 {
			usageWrap()
			return fmt.Errorf("wrap requires a command argument")
		}
		var workDir string
		if dir != "" {
			workDir, err = filepath.Abs(dir)
			if err != nil {
				return err
			}
		} else {
			workDir, err = os.Getwd()
			if err != nil {
				return err
			}
		}
		// Recording must outlive a SIGINT or SIGTERM, which is forwarded to the
		// command rather than ending the wrapper.
		recordCtx := context.WithoutCancel(ctx)
		if err := wrap.EnsureSession(recordCtx, queries, name, workDir); err != nil {
			return err
		}
		logger := slog.New(dblog.NewHandler(queries, slog.LevelError))
		code, err := wrap.Run(wrap.Options{
			Argv:   argv,
			Stdin:  os.Stdin,
			Stdout: os.Stdout,
			OnStatus: func(st status.Status) {
				if err := wrap.RecordStatus(recordCtx, queries, name, workDir, st); err != nil {
					logger.ErrorContext(recordCtx, "record program status failed", "error", err)
				}
			},
			OnError: func(err error) {
				logger.ErrorContext(recordCtx, "wrap relay error", "error", err)
			},
		})
		if err != nil {
			return err
		}
		if code != 0 {
			return exitCodeError(code)
		}
		return nil

	case "server":
		for _, arg := range os.Args[2:] {
			switch arg {
			case "--help", "-h":
				usageServer()
				return nil
			default:
				if strings.HasPrefix(arg, "-") {
					return fmt.Errorf("unknown option: %s", arg)
				}
				return fmt.Errorf("unexpected argument: %s", arg)
			}
		}
		// A hangup ends the session as well, although nothing but kill(1)
		// sends one: the server has no controlling terminal.
		serverCtx, stopServer := signal.NotifyContext(ctx, syscall.SIGHUP)
		defer stopServer()
		// Errors are recorded even once the session is ending.
		logCtx := context.WithoutCancel(ctx)
		logger := slog.New(dblog.NewHandler(queries, slog.LevelError))
		return mux.Serve(serverCtx, mux.ServeOptions{
			OnError: func(err error) {
				logger.ErrorContext(logCtx, "session server error", "error", err)
			},
			// The server keeps the status of its session up to date as long
			// as the session runs, and deletes the session's row once it ends.
			Watch: func(ctx context.Context, s mux.Session) {
				name := s.Getenv(agent.EnvSessionName)
				if name == "" {
					// Only the sessions muxac new creates have rows.
					return
				}
				monitor.Watch(ctx, queries, homeDir, name, s.Dir(), s.Screen, logger)
			},
		})

	default:
		usage()
		return fmt.Errorf("unknown command: %s", os.Args[1])
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `Usage: muxac <command>

Commands:
  new [--name <name>] [--dir <path>] [--env KEY=VALUE ...] [--detach] <command>  Create a new session
  attach [--name <name>] [--dir <path>]                                          Attach to an existing session
  send [--name <name>] [--dir <path>] [options] <message>                        Send a message to the agent of a session
  remove [--name <name>] [--dir <path>]                                          Remove an existing session
  list [--no-header] [--json]                                                    List all muxac sessions with their status
  hook                                                                           Update status based on coding agent hook event (reads JSON from stdin)
  version                                                                        Show version information

Detach from an attached session by pressing Ctrl+b d.

Environment variables:
  MUXAC_PREFIX           Prefix key of the key bindings, such as C-o (default: C-b)
  MUXAC_HISTORY_LIMIT    Lines that went off the screen a session keeps (default: 10000)
  MUXAC_TMPDIR           Directory to make the directory of the sockets in (default: /tmp)`)
}

func usageNew() {
	fmt.Fprintln(os.Stderr, `Usage: muxac new [options] <command>

Create a new session that runs the specified command, and attach to it.
Detach from the session by pressing Ctrl+b d.

Options:
  --name <name>         Session name (default: "default")
  --dir <path>          Working directory (default: current directory)
  --env KEY=VALUE       Set environment variable (can be specified multiple times)
  --detach, -d          Create the session without attaching to it, as from a
                        script or an agent; it needs no terminal
  --help, -h            Show this help message`)
}

func usageSend() {
	fmt.Fprintln(os.Stderr, `Usage: muxac send [options] [--] <message>

Send a message to the agent of a session, as if it were pasted into the
session and submitted with Enter. The message is read from the standard input
if it is "-". It may hold newlines and tabs, but no other control characters.

The message is sent once the agent is ready for it: once it has reported its
status since the session started, and has been idle for a second. send then
waits for the agent to start working on the message, unless the message is a
command, starting with "/". It fails if the agent is not ready in time, as
when it waits for an answer such as whether to allow a tool, or if it does not
take the message. Messages to a session are sent one at a time.

Options:
  --name <name>          Session name (default: "default")
  --dir <path>           Working directory (default: current directory)
  --timeout <duration>   How long to wait for the agent to be ready, and for
                         the messages sent to it before to be taken, such as
                         30s or 5m; 0 waits as long as it takes (default: 1m)
  --no-submit            Type the message without submitting it
  --force                Send the message right away, whatever the status of
                         the agent, without checking that it takes it: for a
                         program that never reports its status. The message
                         is typed into whatever the program shows, such as a
                         dialog
  --help, -h             Show this help message`)
}

func usageAttach() {
	fmt.Fprintln(os.Stderr, `Usage: muxac attach [options]

Attach to an existing session.
Detach from the session by pressing Ctrl+b d.

Options:
  --name <name>    Session name (default: "default")
  --dir <path>     Working directory (default: current directory)
  --help, -h       Show this help message`)
}

func usageRemove() {
	fmt.Fprintln(os.Stderr, `Usage: muxac remove [options]

Remove an existing session and its tracking data.

Options:
  --name <name>    Session name (default: "default")
  --dir <path>     Working directory (default: current directory)
  --help, -h       Show this help message`)
}

func usageList() {
	fmt.Fprintln(os.Stderr, `Usage: muxac list [options]

List all muxac sessions with their status.

Options:
  --no-header    Omit the header row from output
  --json         Output in JSON format
  --help, -h     Show this help message`)
}

func usageHook() {
	fmt.Fprintln(os.Stderr, `Usage: muxac hook

Update session status based on a coding agent hook event.
Reads a JSON hook event from stdin.

Required environment variables:
  MUXAC_SESSION_NAME    The muxac session name

Tool detection:
  GEMINI_PROJECT_DIR    Set by Gemini CLI hooks (detects Gemini)
  CLAUDE_PROJECT_DIR    Set by Claude Code hooks (detects Claude; its events are ignored)
  cwd field on stdin    Falls back to Codex when no env var matches

Options:
  --help, -h    Show this help message`)
}

func usageWrap() {
	fmt.Fprintln(os.Stderr, `Usage: muxac wrap [options] [--] <command> [args...]

Run a command on muxac's own pseudo-terminal and update the session status from
its OSC 7501 reports. muxac new runs every session's command this way.

Options:
  --name <name>    Session name (default: "default")
  --dir <path>     Session directory (default: current directory)
  --help, -h       Show this help message`)
}

func usageServer() {
	fmt.Fprintln(os.Stderr, `Usage: muxac server

Run the server of a session: the process that runs the session's command on a
terminal of its own, serves the clients attached to it, and keeps the status
of the session up to date. muxac new starts one for every session.

Options:
  --help, -h    Show this help message`)
}

func usageVersion() {
	fmt.Fprintln(os.Stderr, `Usage: muxac version

Show the muxac version.

Options:
  --help, -h    Show this help message`)
}
