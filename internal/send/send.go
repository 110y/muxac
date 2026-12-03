// Package send implements the send command: it types a message into the agent
// of a session and submits it, as the user would by pasting the message there
// and pressing Enter, once the agent is ready for it, and checks that the
// agent took it.
package send

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/110y/muxac/internal/database/sqlc"
	"github.com/110y/muxac/internal/mux"
	"github.com/110y/muxac/internal/pathkey"
	"github.com/110y/muxac/internal/status"
	"github.com/110y/muxac/internal/timestamp"
)

const (
	// pollInterval is how often Run reads the status of the session while it
	// waits for the agent.
	pollInterval = 100 * time.Millisecond
	// readyQuiet is how long the agent has to have been idle to be ready for a
	// message: an agent that is starting can report that it is idle, and then
	// work for a moment more, as Codex does.
	readyQuiet = time.Second
	// takeTimeout bounds how long Run waits, once it submitted the message,
	// for the agent to start working on it.
	takeTimeout = 10 * time.Second
)

// Options configures Run.
type Options struct {
	// Timeout bounds how long Run waits for the agent to be ready for the
	// message, and then for the agent to take it, for takeTimeout at most.
	// Zero sets no bound to the former.
	Timeout time.Duration
	// NoSubmit leaves the message in the prompt of the agent, unsubmitted.
	NoSubmit bool
	// Force sends the message right away, whatever the status of the agent,
	// and does not check that the agent takes it: for a program that does not
	// report its status.
	Force bool
}

// Run sends text as a message to the agent of the session identified by
// (name, workDir), and returns once the agent took it.
//
// It waits for the agent to be ready for the message first: to have reported
// its status since the session started, and to have been idle for a moment. A
// message typed into an agent that is starting can be lost, and one typed into
// an agent that waits for an answer, such as whether to allow a tool or to
// trust the directory, would answer it. Once the message is submitted, the
// agent takes it by starting to work on it, which changes its status. A
// message that starts with "/" is a command for the agent, which may not
// change its status, such as /clear: it is only submitted.
//
// Messages are sent one at a time: Run waits for a message being sent to the
// session already to be taken before it waits for the agent to be ready for
// its own, since the agent works on the other message first.
func Run(ctx context.Context, runner mux.Runner, queries *sqlc.Queries, name, workDir, text string, opts Options) (err error) {
	text = normalize(text)
	if err := mux.CheckMessage(text); err != nil {
		return err
	}
	s := &session{
		runner:      runner,
		queries:     queries,
		name:        name,
		path:        workDir,
		sessionName: pathkey.SessionName(name, workDir),
	}
	if !runner.HasSession(ctx, s.sessionName) {
		return fmt.Errorf("session %q does not exist for %s", name, workDir)
	}

	var deadline time.Time
	if opts.Timeout > 0 {
		deadline = time.Now().Add(opts.Timeout)
	}
	unlock, err := s.lock(ctx, deadline)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	if !opts.Force {
		isReady := func(row sqlc.GetSessionRow) bool { return ready(row, time.Now()) }
		if err := s.poll(ctx, deadline, isReady, s.notReady); err != nil {
			return err
		}
	}
	sent := time.Now()
	if err := runner.SendMessage(ctx, s.sessionName, text, !opts.NoSubmit); err != nil {
		return err
	}
	if opts.Force || opts.NoSubmit || strings.HasPrefix(text, "/") {
		return nil
	}
	timeout := takeTimeout
	if opts.Timeout > 0 {
		timeout = min(timeout, opts.Timeout)
	}
	isTaken := func(row sqlc.GetSessionRow) bool { return taken(row, sent) }
	return s.poll(ctx, sent.Add(timeout), isTaken, s.notTaken)
}

// normalize makes the line breaks of text newlines, whatever system wrote
// them, and drops the ones at its end, such as the one that ends a message
// read from a file, which would only add empty lines to the prompt.
func normalize(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	return strings.TrimRight(text, "\n")
}

// ready reports whether the agent of the session whose row is row is ready
// for a message at now: it has reported its status since the session started,
// and it has been idle for readyQuiet. muxac records a session as idle as it
// creates it, before its agent has even started.
func ready(row sqlc.GetSessionRow, now time.Time) bool {
	if !reported(row) || status.Status(row.Status) != status.Idle {
		return false
	}
	// The row changes whenever the status does. A time that cannot be read
	// does not hold the message back.
	updated, err := time.Parse(timestamp.Format, row.UpdatedAt)
	return err != nil || now.Sub(updated) >= readyQuiet
}

// reported reports whether the agent of the session whose row is row has
// reported its status since the session started: through the Program Status
// Protocol (OSC 7501), or through its hooks, which tell which agent it is as
// the agent starts.
func reported(row sqlc.GetSessionRow) bool {
	return row.ProgramStatus != 0 || row.AgentTool != ""
}

// taken reports whether the agent of the session whose row is row took the
// message submitted at sent: its status changed since, as it does once the
// agent starts working on the message, although it may be idle again already.
func taken(row sqlc.GetSessionRow, sent time.Time) bool {
	if status.Status(row.Status) != status.Idle {
		return true
	}
	// A time that cannot be read tells no change.
	updated, err := time.Parse(timestamp.Format, row.UpdatedAt)
	return err == nil && !updated.Before(sent.Truncate(time.Millisecond))
}

// session is the session a message is sent to.
type session struct {
	runner      mux.Runner
	queries     *sqlc.Queries
	name, path  string
	sessionName string
}

// lock takes the lock of the messages of the session (see
// mux.Client.LockMessages), waiting for it until deadline, unless it is zero.
func (s *session) lock(ctx context.Context, deadline time.Time) (func() error, error) {
	lockCtx := ctx
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		lockCtx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	unlock, err := s.runner.LockMessages(lockCtx, s.sessionName)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return nil, fmt.Errorf("another message is being sent to the agent of session %q: give it more time with --timeout", s.name)
	}
	return unlock, err
}

// poll reads the row of the session every pollInterval until done reports
// that it holds, and returns the error timedOut returns for the row last read
// once deadline has passed, unless deadline is zero. found tells whether the
// session had a row then: its server makes it again if it is gone while the
// session runs. poll fails once the session has ended, or ctx is done.
func (s *session) poll(ctx context.Context, deadline time.Time, done func(row sqlc.GetSessionRow) bool, timedOut func(row sqlc.GetSessionRow, found bool) error) error {
	for {
		if !s.runner.HasSession(ctx, s.sessionName) {
			if err := ctx.Err(); err != nil {
				return err
			}
			return fmt.Errorf("session %q for %s ended", s.name, s.path)
		}
		row, err := s.queries.GetSession(ctx, sqlc.GetSessionParams{Name: s.name, Path: s.path})
		found := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if found && done(row) {
			return nil
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return timedOut(row, found)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// notReady tells why the agent was not ready for the message in time.
func (s *session) notReady(row sqlc.GetSessionRow, found bool) error {
	switch {
	case !found || !reported(row):
		// An agent may not report its status while it shows a dialog as it
		// starts, such as Codex asking whether to trust the directory, with
		// the answer to trust it selected.
		return fmt.Errorf("the agent of session %q has not reported that it is ready: it may still be starting, or show a dialog, such as whether to trust the directory, which attaching to the session shows; --force types the message into whatever the program shows, for a program that never reports its status", s.name)
	case status.Status(row.Status) == status.Waiting:
		return fmt.Errorf("the agent of session %q waits for an answer, such as whether to allow a tool or to trust the directory: attach to the session to answer it", s.name)
	default:
		return fmt.Errorf("the agent of session %q is still working: give it more time with --timeout", s.name)
	}
}

// notTaken tells that the agent did not take the message in time.
func (s *session) notTaken(sqlc.GetSessionRow, bool) error {
	return fmt.Errorf("the agent of session %q did not start working on the message: it may not have been submitted", s.name)
}
