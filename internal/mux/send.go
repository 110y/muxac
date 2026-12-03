package mux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// A message is typed into a session as text that the user pasted there and
// then submitted with Enter, so that a program such as a coding agent takes it
// whole: pasted, the newlines it holds are part of it rather than presses of
// Enter, which is only pressed once the program has shown the message.
const (
	// maxMessage bounds the length of a message, which has to fit in the
	// input pending for the program.
	maxMessage = 512 << 10
	// settleQuiet is how long the output of the program has to stop, once the
	// program wrote anything after a message was typed into it, for the
	// message to be taken as shown.
	settleQuiet = 250 * time.Millisecond
	// settleTimeout bounds how long Enter waits for the program to show the
	// message, for a program that shows nothing or never stops writing.
	settleTimeout = 3 * time.Second
	// settlePoll is how often the output of the program is looked at
	// meanwhile.
	settlePoll = 25 * time.Millisecond
	// sendTimeout bounds how long sending a message may take.
	sendTimeout = settleTimeout + 10*time.Second
	// lockPoll is how often a sender waiting for the lock of the messages of a
	// session looks whether it is free.
	lockPoll = 50 * time.Millisecond
)

var (
	// errInputPending tells that a message could not be typed into a session.
	errInputPending = errors.New("the program does not read its input: too much of it is pending")
	// errOldServer tells that a session runs a version of muxac from before
	// messages.
	errOldServer = errors.New("the session runs a version of muxac that cannot take messages: start the session again to send it messages")
)

// CheckMessage tells why text cannot be sent to a session as a message, if it
// cannot. A message is text, never keys: the only control characters it may
// hold are tabs and newlines. Any other, such as ESC, could act on the
// program as the keys it stands for do, as ESC [ 201 ~ would by ending the
// paste early, so that what follows it is taken for keys.
func CheckMessage(text string) error {
	switch {
	case text == "":
		return errors.New("the message is empty")
	case len(text) > maxMessage:
		return fmt.Errorf("the message is longer than %d KiB", maxMessage>>10)
	case !utf8.ValidString(text):
		return errors.New("the message is not valid UTF-8")
	}
	for _, r := range text {
		if r != '\t' && r != '\n' && (r < 0x20 || (r >= 0x7f && r <= 0x9f)) {
			return fmt.Errorf("the message holds the control character %U: only tabs and newlines may be sent", r)
		}
	}
	return nil
}

// SendMessage types text into the session as a message (see CheckMessage),
// and presses Enter to submit it if submit is set. The text is pasted if the
// session's program set bracketed paste mode, as coding agents do; a program
// that did not takes it as typed keys, which it can only be if it is a single
// line without tabs. SendMessage returns once the session has taken the
// message, which does not tell whether the program acted on it.
func (c *Client) SendMessage(ctx context.Context, sessionName, text string, submit bool) error {
	if err := CheckMessage(text); err != nil {
		return err
	}
	conn, err := c.dial(ctx, sessionName)
	if errors.Is(err, errNoSession) {
		return fmt.Errorf("can't find session: %s", sessionName)
	}
	if err != nil {
		return err
	}
	res, err := roundTrip(ctx, conn, request{Version: protocolVersion, Op: opSend, Text: text, Submit: submit}, sendTimeout)
	if res.Error == fmt.Sprintf("unknown request %q", opSend) {
		err = errOldServer
	}
	return errors.Join(err, conn.Close())
}

// LockMessages takes the lock of the messages of the session, once it is
// free, and returns the function that releases it. A sender holds it from
// before it waits for the program to be ready for a message until the program
// took the message, so that messages are sent one at a time, each once the
// program is ready for it: a message typed into a program busy with the one
// before could answer a question the program asks meanwhile, such as whether
// to allow a tool. LockMessages gives up waiting once ctx is done.
func (c *Client) LockMessages(ctx context.Context, sessionName string) (func() error, error) {
	dir, err := socketDir(false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("can't find session: %s", sessionName)
	}
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(sendLockPath(socketPath(dir, sessionName)), os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		// The servers that take messages make the file as they start.
		if c.HasSession(ctx, sessionName) {
			return nil, errOldServer
		}
		return nil, fmt.Errorf("can't find session: %s", sessionName)
	}
	if err != nil {
		return nil, err
	}
	for {
		locked, err := tryLock(f)
		if err != nil {
			return nil, errors.Join(err, f.Close())
		}
		if locked {
			// Closing the file releases the lock.
			return f.Close, nil
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), f.Close())
		case <-time.After(lockPoll):
		}
	}
}

// tryLock takes the lock of f if it is free, and reports whether it did.
func tryLock(f *os.File) (bool, error) {
	conn, err := f.SyscallConn()
	if err != nil {
		return false, err
	}
	var flockErr error
	if err := conn.Control(func(fd uintptr) {
		flockErr = unix.Flock(int(fd), unix.LOCK_EX|unix.LOCK_NB)
	}); err != nil {
		return false, err
	}
	switch {
	case flockErr == nil:
		return true, nil
	case errors.Is(flockErr, unix.EWOULDBLOCK), errors.Is(flockErr, unix.EINTR):
		return false, nil
	default:
		return false, fmt.Errorf("lock %s: %w", f.Name(), flockErr)
	}
}

// send types text into the session as a message (see Client.SendMessage),
// once the message being typed already, if any, is, and presses Enter if
// submit is set once the program has shown the message.
func (s *server) send(text string, submit bool) error {
	if err := CheckMessage(text); err != nil {
		return err
	}
	s.sending.Lock()
	defer s.sending.Unlock()

	s.mu.Lock()
	paste := s.term.BracketedPaste()
	s.mu.Unlock()
	input := []byte(text)
	switch {
	case paste:
		input = slices.Concat(pasteStart, input, pasteEnd)
	case strings.ContainsAny(text, "\t\n"):
		// Typed, a newline would submit what comes before it, and a tab
		// would be taken for the key.
		return errors.New("the program does not take pasted text: a message to it must be a single line without tabs")
	}
	typed := time.Now()
	if !s.input.push(input) {
		return errInputPending
	}
	if !submit {
		return nil
	}
	s.settle(typed)
	if !s.input.push([]byte{'\r'}) {
		return errInputPending
	}
	return nil
}

// settle waits for the program to have shown what was typed into it at
// typed: for its output to have stopped for settleQuiet once it wrote
// anything after typed, or for settleTimeout to have passed. Enter pressed
// right after the paste would race with the program taking it: a coding agent
// can take an Enter that comes in the same burst of input as the paste for a
// newline of it, or submit what it has taken of the paste so far.
func (s *server) settle(typed time.Time) {
	deadline := typed.Add(settleTimeout)
	for {
		time.Sleep(settlePoll)
		s.mu.Lock()
		last := s.outputAt
		s.mu.Unlock()
		now := time.Now()
		if (last.After(typed) && now.Sub(last) >= settleQuiet) || !now.Before(deadline) {
			return
		}
	}
}
