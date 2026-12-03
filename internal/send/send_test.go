package send_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/110y/muxac/internal/database"
	"github.com/110y/muxac/internal/database/sqlc"
	"github.com/110y/muxac/internal/mux"
	"github.com/110y/muxac/internal/send"
	"github.com/110y/muxac/internal/status"
	"github.com/110y/muxac/internal/timestamp"
)

const (
	name        = "default"
	dir         = "/home/user/project"
	sessionName = "muxac-default@home@user@project"
)

// fakeMux is a mux.Runner whose session's agent the test plays.
type fakeMux struct {
	mu       sync.Mutex
	sessions map[string]bool
	sent     []sentMessage
	// onSend, if not nil, plays the agent as a message is sent to it.
	onSend func()
	// lock holds a value while the lock of the session's messages is taken.
	lock chan struct{}
}

var _ mux.Runner = (*fakeMux)(nil)

type sentMessage struct {
	text   string
	submit bool
	at     time.Time
}

func newFakeMux() *fakeMux {
	return &fakeMux{
		sessions: map[string]bool{sessionName: true},
		lock:     make(chan struct{}, 1),
	}
}

func (f *fakeMux) LockMessages(ctx context.Context, _ string) (func() error, error) {
	select {
	case f.lock <- struct{}{}:
		return func() error {
			<-f.lock
			return nil
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (f *fakeMux) HasSession(_ context.Context, sessionName string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.sessions[sessionName]
}

func (f *fakeMux) end() {
	f.mu.Lock()
	defer f.mu.Unlock()

	delete(f.sessions, sessionName)
}

func (f *fakeMux) AttachSession(_ context.Context, _ string) error { return nil }

func (f *fakeMux) NewSession(_ context.Context, _, _ string, _ []string, _ string) error {
	return nil
}

func (f *fakeMux) NewDetachedSession(_ context.Context, _, _ string, _ []string, _ string) error {
	return nil
}

func (f *fakeMux) SendMessage(_ context.Context, _, text string, submit bool) error {
	f.mu.Lock()
	f.sent = append(f.sent, sentMessage{text: text, submit: submit, at: time.Now()})
	onSend := f.onSend
	f.mu.Unlock()
	if onSend != nil {
		onSend()
	}
	return nil
}

func (f *fakeMux) messages() []sentMessage {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]sentMessage(nil), f.sent...)
}

func (f *fakeMux) ListSessionNames(_ context.Context) ([]string, error) { return nil, nil }

func (f *fakeMux) KillSession(_ context.Context, _ string) error { return nil }

func at(t time.Time) string {
	return t.UTC().Format(timestamp.Format)
}

// create records the session as `muxac new` does, as idle before its agent
// has even started. Like report, it may be called from another goroutine than
// the test's.
func create(t *testing.T, queries *sqlc.Queries) {
	t.Helper()

	if err := queries.InitSessionStatus(context.WithoutCancel(t.Context()), sqlc.InitSessionStatusParams{
		Name:      name,
		Path:      dir,
		Status:    string(status.Idle),
		UpdatedAt: timestamp.Now(),
	}); err != nil {
		t.Error(err)
	}
}

// report records st as reported by the agent, through the Program Status
// Protocol, at when.
func report(t *testing.T, queries *sqlc.Queries, st status.Status, when time.Time) {
	t.Helper()

	if err := queries.UpdateSessionProgramStatus(context.WithoutCancel(t.Context()), sqlc.UpdateSessionProgramStatusParams{
		Status:    string(st),
		UpdatedAt: at(when),
		Name:      name,
		Path:      dir,
	}); err != nil {
		t.Error(err)
	}
}

// readyAgent records an agent that reported being idle a while ago.
func readyAgent(t *testing.T, queries *sqlc.Queries) {
	t.Helper()

	create(t, queries)
	report(t, queries, status.Idle, time.Now().Add(-2*time.Second))
}

// taking plays an agent that starts working on the message sent to it.
func taking(t *testing.T, queries *sqlc.Queries) func() {
	return func() { report(t, queries, status.Running, time.Now()) }
}

func TestRun_SendsToAReadyAgent(t *testing.T) {
	t.Parallel()

	queries := database.SetupTestDB(t)
	fm := newFakeMux()
	readyAgent(t, queries)
	fm.onSend = taking(t, queries)

	if err := send.Run(t.Context(), fm, queries, name, dir, "fix the bug", send.Options{Timeout: 5 * time.Second}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	sent := fm.messages()
	if len(sent) != 1 || sent[0].text != "fix the bug" || !sent[0].submit {
		t.Errorf("sent %+v, want the message, submitted", sent)
	}
}

func TestRun_WaitsUntilTheAgentHasBeenIdleForAMoment(t *testing.T) {
	t.Parallel()

	queries := database.SetupTestDB(t)
	fm := newFakeMux()
	create(t, queries)
	fm.onSend = taking(t, queries)

	// As Codex does as it starts: it reports being idle, works for a moment,
	// and is idle again.
	settledAt := make(chan time.Time, 1)
	go func() {
		time.Sleep(200 * time.Millisecond)
		report(t, queries, status.Idle, time.Now())
		time.Sleep(200 * time.Millisecond)
		report(t, queries, status.Running, time.Now())
		time.Sleep(200 * time.Millisecond)
		settled := time.Now()
		report(t, queries, status.Idle, settled)
		settledAt <- settled
	}()
	if err := send.Run(t.Context(), fm, queries, name, dir, "fix the bug", send.Options{Timeout: 10 * time.Second}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	settled := <-settledAt
	sent := fm.messages()
	if len(sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(sent))
	}
	// The status is recorded to the millisecond.
	if waited := sent[0].at.Sub(settled); waited < time.Second-time.Millisecond {
		t.Errorf("sent the message %v after the agent was last idle, want a second at least", waited)
	}
}

func TestRun_SendsOneMessageAtATime(t *testing.T) {
	t.Parallel()

	queries := database.SetupTestDB(t)
	fm := newFakeMux()
	readyAgent(t, queries)
	// The agent works on each message for a moment, and is idle again.
	var mu sync.Mutex
	var turnsEnded []time.Time
	var turns sync.WaitGroup
	fm.onSend = func() {
		report(t, queries, status.Running, time.Now())
		turns.Go(func() {
			time.Sleep(300 * time.Millisecond)
			ended := time.Now()
			report(t, queries, status.Idle, ended)
			mu.Lock()
			turnsEnded = append(turnsEnded, ended)
			mu.Unlock()
		})
	}

	// Both senders find the agent ready.
	var senders sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		senders.Go(func() {
			errs[i] = send.Run(t.Context(), fm, queries, name, dir, "fix the bug", send.Options{Timeout: 10 * time.Second})
		})
	}
	senders.Wait()
	turns.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	}
	sent := fm.messages()
	if len(sent) != 2 || len(turnsEnded) != 2 {
		t.Fatalf("sent %d messages, of which %d turns ended, want 2", len(sent), len(turnsEnded))
	}
	// The second message is only sent once the agent is ready for it again:
	// typed while the agent works on the first one, it could answer a
	// question the agent asks meanwhile. The status is recorded to the
	// millisecond.
	if waited := sent[1].at.Sub(turnsEnded[0]); waited < time.Second-time.Millisecond {
		t.Errorf("sent the second message %v after the agent was done with the first one, want a second at least", waited)
	}
}

func TestRun_AnotherMessageBeingSent(t *testing.T) {
	t.Parallel()

	queries := database.SetupTestDB(t)
	fm := newFakeMux()
	readyAgent(t, queries)
	unlock, err := fm.LockMessages(t.Context(), sessionName)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unlock(); err != nil {
			t.Error(err)
		}
	})

	err = send.Run(t.Context(), fm, queries, name, dir, "fix the bug", send.Options{Timeout: 300 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "another message is being sent") {
		t.Errorf("Run: %v, want an error telling that another message is being sent", err)
	}
	if sent := fm.messages(); len(sent) != 0 {
		t.Errorf("sent %+v while another message was being sent", sent)
	}
}

func TestRun_AgentReportingThroughHooks(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	queries := database.SetupTestDB(t)
	fm := newFakeMux()
	create(t, queries)
	// Its SessionStart hook tells which agent it is.
	if err := queries.UpdateAgentTool(ctx, sqlc.UpdateAgentToolParams{
		AgentTool: "codex",
		UpdatedAt: at(time.Now().Add(-2 * time.Second)),
		Name:      name,
		Path:      dir,
	}); err != nil {
		t.Fatal(err)
	}
	fm.onSend = func() {
		if err := queries.UpsertSessionStatus(context.WithoutCancel(ctx), sqlc.UpsertSessionStatusParams{
			Name:      name,
			Path:      dir,
			Status:    string(status.Running),
			UpdatedAt: timestamp.Now(),
		}); err != nil {
			t.Error(err)
		}
	}

	if err := send.Run(ctx, fm, queries, name, dir, "fix the bug", send.Options{Timeout: 5 * time.Second}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if sent := fm.messages(); len(sent) != 1 {
		t.Errorf("sent %d messages, want 1", len(sent))
	}
}

func TestRun_AgentNotReady(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// agent records what the agent reported, if anything.
		agent func(t *testing.T, queries *sqlc.Queries)
		want  string
	}{
		{
			name:  "starting",
			agent: create,
			want:  "has not reported that it is ready",
		},
		{
			name: "waiting for an answer",
			agent: func(t *testing.T, queries *sqlc.Queries) {
				t.Helper()

				create(t, queries)
				report(t, queries, status.Waiting, time.Now())
			},
			want: "waits for an answer",
		},
		{
			name: "working",
			agent: func(t *testing.T, queries *sqlc.Queries) {
				t.Helper()

				create(t, queries)
				report(t, queries, status.Running, time.Now())
			},
			want: "is still working",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			queries := database.SetupTestDB(t)
			fm := newFakeMux()
			tc.agent(t, queries)

			err := send.Run(t.Context(), fm, queries, name, dir, "fix the bug", send.Options{Timeout: 300 * time.Millisecond})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Run: %v, want an error containing %q", err, tc.want)
			}
			if sent := fm.messages(); len(sent) != 0 {
				t.Errorf("sent %+v to an agent that was not ready", sent)
			}
		})
	}
}

func TestRun_WaitsForTheRowToBeMadeAgain(t *testing.T) {
	t.Parallel()

	queries := database.SetupTestDB(t)
	fm := newFakeMux()
	fm.onSend = taking(t, queries)

	// The session runs, but its row is gone until its server makes it again.
	go func() {
		time.Sleep(200 * time.Millisecond)
		readyAgent(t, queries)
	}()
	if err := send.Run(t.Context(), fm, queries, name, dir, "fix the bug", send.Options{Timeout: 5 * time.Second}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if sent := fm.messages(); len(sent) != 1 {
		t.Errorf("sent %d messages, want 1", len(sent))
	}
}

func TestRun_MessageNotTaken(t *testing.T) {
	t.Parallel()

	queries := database.SetupTestDB(t)
	fm := newFakeMux()
	readyAgent(t, queries)

	err := send.Run(t.Context(), fm, queries, name, dir, "fix the bug", send.Options{Timeout: 500 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "did not start working on the message") {
		t.Errorf("Run: %v, want an error telling that the agent did not take the message", err)
	}
	if sent := fm.messages(); len(sent) != 1 {
		t.Errorf("sent %d messages, want 1", len(sent))
	}
}

func TestRun_MessageTakenByAnAgentIdleAgainAlready(t *testing.T) {
	t.Parallel()

	queries := database.SetupTestDB(t)
	fm := newFakeMux()
	readyAgent(t, queries)
	fm.onSend = func() {
		report(t, queries, status.Running, time.Now())
		report(t, queries, status.Idle, time.Now())
	}

	if err := send.Run(t.Context(), fm, queries, name, dir, "fix the bug", send.Options{Timeout: 5 * time.Second}); err != nil {
		t.Errorf("Run: %v", err)
	}
}

func TestRun_SentWithoutCheckingTheAgent(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		text string
		opts send.Options
		// submit tells whether the message is submitted.
		submit bool
	}{
		{
			name:   "forced to an agent that has not reported",
			text:   "fix the bug",
			opts:   send.Options{Force: true},
			submit: true,
		},
		{
			name: "not submitted",
			text: "fix the bug",
			opts: send.Options{NoSubmit: true},
		},
		{
			name:   "command",
			text:   "/clear",
			submit: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			queries := database.SetupTestDB(t)
			fm := newFakeMux()
			if tc.opts.Force {
				create(t, queries)
			} else {
				readyAgent(t, queries)
			}

			// The agent does not take the message, as it may not for a
			// command, and does not need to for the others.
			if err := send.Run(t.Context(), fm, queries, name, dir, tc.text, tc.opts); err != nil {
				t.Fatalf("Run: %v", err)
			}
			sent := fm.messages()
			if len(sent) != 1 || sent[0].text != tc.text || sent[0].submit != tc.submit {
				t.Errorf("sent %+v, want %q, submitted: %t", sent, tc.text, tc.submit)
			}
		})
	}
}

func TestRun_NormalizesLineBreaks(t *testing.T) {
	t.Parallel()

	queries := database.SetupTestDB(t)
	fm := newFakeMux()
	readyAgent(t, queries)
	fm.onSend = taking(t, queries)

	if err := send.Run(t.Context(), fm, queries, name, dir, "line 1\r\nline 2\rline 3\n\n", send.Options{Timeout: 5 * time.Second}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if sent := fm.messages(); len(sent) != 1 || sent[0].text != "line 1\nline 2\nline 3" {
		t.Errorf("sent %+v, want the lines joined by newlines, without the ones at the end", sent)
	}
}

func TestRun_RefusesMessagesThatAreNotText(t *testing.T) {
	t.Parallel()

	for _, text := range []string{"\n\n", "allow\x1b[Z"} {
		queries := database.SetupTestDB(t)
		fm := newFakeMux()
		readyAgent(t, queries)

		if err := send.Run(t.Context(), fm, queries, name, dir, text, send.Options{}); err == nil {
			t.Errorf("Run(%q) sent the message", text)
		}
		if sent := fm.messages(); len(sent) != 0 {
			t.Errorf("Run(%q) sent %+v", text, sent)
		}
	}
}

func TestRun_MissingSession(t *testing.T) {
	t.Parallel()

	queries := database.SetupTestDB(t)
	fm := newFakeMux()
	fm.end()

	err := send.Run(t.Context(), fm, queries, name, dir, "fix the bug", send.Options{})
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("Run: %v, want an error telling that the session does not exist", err)
	}
}

func TestRun_SessionEndsWhileWaiting(t *testing.T) {
	t.Parallel()

	queries := database.SetupTestDB(t)
	fm := newFakeMux()
	create(t, queries)

	go func() {
		time.Sleep(200 * time.Millisecond)
		fm.end()
	}()
	// Without a timeout, Run waits as long as the session runs.
	err := send.Run(t.Context(), fm, queries, name, dir, "fix the bug", send.Options{})
	if err == nil || !strings.Contains(err.Error(), "ended") {
		t.Errorf("Run: %v, want an error telling that the session ended", err)
	}
	if sent := fm.messages(); len(sent) != 0 {
		t.Errorf("sent %+v to a session that ended", sent)
	}
}

func TestRun_Interrupted(t *testing.T) {
	t.Parallel()

	queries := database.SetupTestDB(t)
	fm := newFakeMux()
	create(t, queries)

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := send.Run(ctx, fm, queries, name, dir, "fix the bug", send.Options{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Run: %v, want the context's error", err)
	}
}
