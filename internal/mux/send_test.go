package mux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCheckMessage(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		text string
		ok   bool
	}{
		{name: "text", text: "fix the bug", ok: true},
		{name: "tabs and newlines", text: "line 1\n\tline 2", ok: true},
		{name: "non-ASCII", text: "バグを直して 🐛", ok: true},
		{name: "longest", text: strings.Repeat("a", maxMessage), ok: true},
		{name: "empty", text: ""},
		{name: "too long", text: strings.Repeat("a", maxMessage+1)},
		{name: "end of paste", text: "a\x1b[201~b"},
		{name: "carriage return", text: "a\rb"},
		{name: "other C0 control", text: "a\x03b"},
		{name: "DEL", text: "a\x7fb"},
		{name: "C1 control", text: "a\u009b201~b"},
		{name: "invalid UTF-8", text: "a\x9b201~b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if err := CheckMessage(tc.text); (err == nil) != tc.ok {
				t.Errorf("CheckMessage(%.20q) = %v, want ok: %t", tc.text, err, tc.ok)
			}
		})
	}
}

// startProgram creates a session that runs the test program, and waits for
// the program to be ready.
func startProgram(t *testing.T, c *Client, name, program string) {
	t.Helper()

	killOnCleanup(t, c, name)
	if err := c.newDetachedSession(t.Context(), name, nil, programCommand(t, program)); err != nil {
		t.Fatalf("newDetachedSession: %v", err)
	}
	waitScreen(t, c, name, "ready")
}

// waitScreen waits for the screen of the session to show s.
func waitScreen(t *testing.T, c *Client, name, s string) {
	t.Helper()

	eventually(t, fmt.Sprintf("%q on the screen", s), func() bool {
		text, err := c.captureScreen(t.Context(), name)
		return err == nil && strings.Contains(text, s)
	})
}

// input returns the input the echo program shows on the screen of the
// session, whichever chunks it read it in.
func input(t *testing.T, c *Client, name string) string {
	t.Helper()

	text, err := c.captureScreen(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	var in strings.Builder
	for line := range strings.SplitSeq(text, "\n") {
		quoted, ok := strings.CutPrefix(line, "in:")
		if !ok {
			continue
		}
		s, err := strconv.Unquote(quoted)
		if err != nil {
			t.Fatalf("unquote %s: %v", quoted, err)
		}
		in.WriteString(s)
	}
	return in.String()
}

// pasted returns s as the program gets it pasted.
func pasted(s string) string {
	return string(pasteStart) + s + string(pasteEnd)
}

func TestNewDetachedSession(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	c := newTestClient(t)
	name := sessionName(t)
	killOnCleanup(t, c, name)

	dir := t.TempDir()
	if err := c.NewDetachedSession(ctx, name, dir, []string{"MUXAC_TEST_VAR=set"}, programCommand(t, "echo")); err != nil {
		t.Fatalf("NewDetachedSession: %v", err)
	}
	// The command runs in the session's directory, with the variables added,
	// whose line may wrap on the screen of the default size.
	eventually(t, "the program to tell its directory", func() bool {
		text, err := c.captureScreen(ctx, name)
		return err == nil && strings.Contains(strings.ReplaceAll(text, "\n", ""), "readyenv:setwd:"+dir)
	})
}

func TestSendMessageTypedWithoutBracketedPaste(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	c := newTestClient(t)
	name := sessionName(t)
	startProgram(t, c, name, "echo")

	if err := c.SendMessage(ctx, name, "hello", true); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	// The program that did not set bracketed paste mode gets the message as
	// typed keys, and Enter apart from it.
	waitScreen(t, c, name, `in:"hello"`+"\n"+`in:"\r"`)

	// Typed, the newline of a message would submit what comes before it.
	if err := c.SendMessage(ctx, name, "two\nlines", true); err == nil || !strings.Contains(err.Error(), "does not take pasted text") {
		t.Errorf("SendMessage of two lines: %v, want an error telling that the program does not take pasted text", err)
	}
	if err := c.SendMessage(ctx, name, "a\ttab", true); err == nil || !strings.Contains(err.Error(), "does not take pasted text") {
		t.Errorf("SendMessage with a tab: %v, want an error telling that the program does not take pasted text", err)
	}
}

func TestSendMessagePasted(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	c := newTestClient(t)
	name := sessionName(t)
	startProgram(t, c, name, "paste")

	if err := c.SendMessage(ctx, name, "two\nlines\tand a tab", true); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	// The newline and the tab are part of the paste, and Enter comes apart
	// from it.
	waitScreen(t, c, name, fmt.Sprintf("in:%q\nin:%q", pasted("two\nlines\tand a tab"), "\r"))
}

func TestSendMessageWithoutSubmitting(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	c := newTestClient(t)
	name := sessionName(t)
	startProgram(t, c, name, "paste")

	if err := c.SendMessage(ctx, name, "first", false); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	waitScreen(t, c, name, fmt.Sprintf("in:%q", pasted("first")))
	if err := c.SendMessage(ctx, name, "second", true); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	// Enter is only pressed for the second message.
	want := pasted("first") + pasted("second") + "\r"
	eventually(t, "the second message to be submitted", func() bool {
		return input(t, c, name) == want
	})
}

func TestSendMessageWaitsForTheProgramToShowIt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	c := newTestClient(t)
	name := sessionName(t)
	startProgram(t, c, name, "late")

	if err := c.SendMessage(ctx, name, "hello", true); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	// Enter is pressed once the program has shown the message, which it takes
	// a moment to.
	waitScreen(t, c, name, fmt.Sprintf("in:%q\nenter, after what came before was shown:true", pasted("hello")))
}

func TestSendMessagesDoNotMix(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	c := newTestClient(t)
	name := sessionName(t)
	startProgram(t, c, name, "paste")

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, text := range []string{"one", "two"} {
		wg.Go(func() {
			errs[i] = c.SendMessage(ctx, name, text, true)
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("SendMessage: %v", err)
		}
	}
	// Each message is submitted before the other one is typed.
	one, two := pasted("one")+"\r", pasted("two")+"\r"
	eventually(t, "both messages to be submitted", func() bool {
		in := input(t, c, name)
		return in == one+two || in == two+one
	})
}

func TestSessionRefusesControlCharactersInMessages(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	c := newTestClient(t)
	name := sessionName(t)
	startProgram(t, c, name, "paste")

	// As a client that did not check the message itself.
	conn, err := c.dial(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	_, err = roundTrip(ctx, conn, request{Version: protocolVersion, Op: opSend, Text: "a\x1b[201~\x1b[Z", Submit: true}, sendTimeout)
	if err := conn.Close(); err != nil {
		t.Error(err)
	}
	if err == nil || !strings.Contains(err.Error(), "control character") {
		t.Fatalf("sending a message with escape sequences: %v, want an error telling about the control character", err)
	}
	// Nothing of it was typed.
	if err := c.SendMessage(ctx, name, "next", true); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	want := pasted("next") + "\r"
	eventually(t, "the next message to be submitted", func() bool {
		return input(t, c, name) == want
	})
}

func TestLockMessages(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	c := newTestClient(t)
	name := sessionName(t)
	killOnCleanup(t, c, name)
	if err := c.newDetachedSession(ctx, name, nil, "exec sleep 60"); err != nil {
		t.Fatalf("newDetachedSession: %v", err)
	}

	unlock, err := c.LockMessages(ctx, name)
	if err != nil {
		t.Fatalf("LockMessages: %v", err)
	}
	// Another sender waits for the lock as long as it is taken.
	waitCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if _, err := c.LockMessages(waitCtx, name); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("LockMessages while the lock is taken: %v, want to give up waiting", err)
	}
	locked := make(chan error, 1)
	go func() {
		release, err := c.LockMessages(ctx, name)
		if err == nil {
			err = release()
		}
		locked <- err
	}()
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-locked:
		if err != nil {
			t.Errorf("LockMessages once the lock is released: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for the lock to be taken once released")
	}

	// The file of the lock lasts as long as the session.
	dir, err := socketDir(false)
	if err != nil {
		t.Fatal(err)
	}
	path := sendLockPath(socketPath(dir, name))
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the file of the lock of a running session: %v", err)
	}
	if err := c.KillSession(ctx, name); err != nil {
		t.Fatalf("KillSession: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file of the lock outlived the session: %v", err)
	}
	if _, err := c.LockMessages(ctx, name); err == nil || !strings.Contains(err.Error(), "can't find session") {
		t.Errorf("LockMessages of a missing session: %v, want an error telling that it can't find it", err)
	}
}

func TestLockMessagesOfASessionOfAnOlderMuxac(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	c := newTestClient(t)
	name := sessionName(t)
	killOnCleanup(t, c, name)
	if err := c.newDetachedSession(ctx, name, nil, "exec sleep 60"); err != nil {
		t.Fatalf("newDetachedSession: %v", err)
	}
	// As the server of a version of muxac from before messages, which does not
	// make the file of the lock.
	dir, err := socketDir(false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(sendLockPath(socketPath(dir, name))); err != nil {
		t.Fatal(err)
	}
	if _, err := c.LockMessages(ctx, name); !errors.Is(err, errOldServer) {
		t.Errorf("LockMessages: %v, want %v", err, errOldServer)
	}
}

func TestSendMessageToMissingSession(t *testing.T) {
	t.Parallel()

	c := newTestClient(t)
	if err := c.SendMessage(t.Context(), sessionName(t), "hello", true); err == nil || !strings.Contains(err.Error(), "can't find session") {
		t.Errorf("SendMessage to a missing session: %v, want an error telling that it can't find it", err)
	}
}
