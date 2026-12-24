package testenv

import (
	"bufio"
	"io"
	"strings"
	"testing"
	"time"
)

// SSEFrame is one server-sent event.
type SSEFrame struct {
	ID    string
	Event string
	Data  string
}

// SSEFramer streams SSE frames from a single response body. Use Next() to
// pull one frame at a time so tests can synchronize between frames (e.g.,
// "wait for the drain frame before issuing the live mutation"). A single
// long-lived goroutine owns the bufio.Reader; concurrent ReadString on the
// same reader is undefined behavior.
type SSEFramer struct {
	framesCh chan SSEFrame
	DoneCh   chan struct{}
}

// NewSSEFramer starts reading frames from body.
func NewSSEFramer(body io.Reader) *SSEFramer {
	f := &SSEFramer{
		framesCh: make(chan SSEFrame, 8),
		DoneCh:   make(chan struct{}),
	}
	go func() {
		defer close(f.framesCh)
		defer close(f.DoneCh)
		rd := bufio.NewReader(body)
		cur := SSEFrame{}
		for {
			s, err := rd.ReadString('\n')
			if err != nil {
				return
			}
			line := strings.TrimRight(s, "\r\n")
			switch {
			case line == "":
				if cur.ID != "" || cur.Event != "" || cur.Data != "" {
					f.framesCh <- cur
					cur = SSEFrame{}
				}
			case strings.HasPrefix(line, ":"):
				// comment / heartbeat — ignore
			case strings.HasPrefix(line, "id: "):
				cur.ID = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "event: "):
				cur.Event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				cur.Data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	return f
}

// Next returns the next frame, or false when the stream ends or timeout passes.
func (f *SSEFramer) Next(t *testing.T, timeout time.Duration) (SSEFrame, bool) {
	t.Helper()
	select {
	case fr, ok := <-f.framesCh:
		return fr, ok
	case <-time.After(timeout):
		return SSEFrame{}, false
	}
}

// RequireInboxFrame checks the complete payload and absence of an event ID.
func (f *SSEFramer) RequireInboxFrame(t *testing.T, event string) {
	t.Helper()
	frame, ok := f.Next(t, 10*time.Second)
	if !ok || frame != (SSEFrame{Event: event, Data: "{}"}) {
		t.Fatalf("expected %s with empty object and no ID, got %+v (received: %t)", event, frame, ok)
	}
}
