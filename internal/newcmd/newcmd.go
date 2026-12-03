package newcmd

import (
	"context"
	"fmt"
	"strings"

	"github.com/110y/muxac/internal/agent"
	"github.com/110y/muxac/internal/database/sqlc"
	"github.com/110y/muxac/internal/mux"
	"github.com/110y/muxac/internal/pathkey"
	"github.com/110y/muxac/internal/status"
	"github.com/110y/muxac/internal/timestamp"
)

// Run executes the new command. It creates a new session identified by
// (name, workDir), which runs command in workDir, and attaches the terminal
// to it, unless detach is set: it then returns once the session runs, as
// `muxac new --detach` does for a script or an agent that starts sessions
// without a terminal to attach. Returns an error if a session with the same
// identity already exists.
//
// exe is the path of the muxac executable. The session runs the command
// through `muxac wrap`, which puts it on a pseudo-terminal of its own so that
// muxac can receive the status the agent reports through escape sequences
// (see package wrap).
func Run(ctx context.Context, runner mux.Runner, queries *sqlc.Queries, exe, name, workDir, command string, env []string, detach bool) error {
	sessionName := pathkey.SessionName(name, workDir)

	if runner.HasSession(ctx, sessionName) {
		return fmt.Errorf("session %q already exists for %s", name, workDir)
	}

	if err := queries.InitSessionStatus(ctx, sqlc.InitSessionStatusParams{
		Name:      name,
		Path:      workDir,
		Status:    string(status.Idle),
		UpdatedAt: timestamp.Now(),
	}); err != nil {
		return err
	}

	env = append(env, agent.EnvSessionName+"="+name)

	command = wrapCommand(exe, name, workDir, command)
	if detach {
		return runner.NewDetachedSession(ctx, sessionName, workDir, env, command)
	}
	return runner.NewSession(ctx, sessionName, workDir, env, command)
}

// wrapCommand returns the shell command the session runs: command, stripped
// of inherited agent session variables, under `muxac wrap`. command itself is
// left unquoted so the shell still parses it as before (arguments, quoting
// and VAR=value assignments).
func wrapCommand(exe, name, workDir, command string) string {
	if command == "" {
		return command
	}
	return strings.Join([]string{
		shellQuote(exe), "wrap",
		"--name", shellQuote(name),
		"--dir", shellQuote(workDir),
		"--",
		stripInheritedAgentSessionEnv(command),
	}, " ")
}

// shellQuote quotes s as a single word for the shell the session runs its
// command with.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// inheritedAgentSessionEnvVars are variables that Claude Code sets for its own
// process and passes down to its children. When muxac is run from inside a
// Claude Code session, as an agent starting sessions with `muxac new --detach`
// does, the session it creates inherits them from muxac's own environment. A
// freshly launched Claude Code then sees CLAUDECODE / CLAUDE_CODE_SESSION_ID
// already set, treats itself as a nested, already-identified session, and
// stops persisting its transcript to
// ~/.claude/projects/<dir>/<session-id>.jsonl, so the session cannot be
// resumed. Newer versions mark their children with CLAUDE_CODE_CHILD_SESSION,
// and turn transcript saving off when they find that marker inherited.
var inheritedAgentSessionEnvVars = []string{
	"CLAUDE_CODE_SESSION_ID",
	"CLAUDECODE",
	"CLAUDE_PROJECT_DIR",
	"CLAUDE_CODE_CHILD_SESSION",
}

// stripInheritedAgentSessionEnv wraps command so that it runs with the inherited
// session-identity variables unset, letting each session start as a fresh
// top-level session. Unsetting them is safe for every agent: Claude Code
// repopulates the correct values for its own run, and a stale CLAUDE_PROJECT_DIR
// otherwise makes muxac misdetect Codex/Gemini sessions as Claude.
func stripInheritedAgentSessionEnv(command string) string {
	if command == "" {
		return command
	}

	words := []string{"env"}
	for _, v := range inheritedAgentSessionEnvVars {
		words = append(words, "-u", v)
	}

	return strings.Join(append(words, command), " ")
}
