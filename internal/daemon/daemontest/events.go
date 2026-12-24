package daemontest

import (
	"context"
	"crypto/x509"
	"encoding/json/v2"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kit/stacktest"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/diagnostics"
	"go.kenn.io/kata/internal/mcpevents"
)

// PublisherSink records the events the daemon passes to its hooks sink.
type PublisherSink struct {
	mu     sync.Mutex
	events []db.Event
}

// Enqueue records the event.
func (s *PublisherSink) Enqueue(evt db.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, evt)
}

// IDs returns the recorded event IDs in arrival order.
func (s *PublisherSink) IDs() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]int64, 0, len(s.events))
	for _, evt := range s.events {
		out = append(out, evt.ID)
	}
	return out
}

// SSEFrame is one server-sent event.
type SSEFrame = testenv.SSEFrame

// SSEFramer reads events from a single response.
type SSEFramer = testenv.SSEFramer

// NewSSEFramer starts reading frames from body.
func NewSSEFramer(body io.Reader) *SSEFramer {
	return testenv.NewSSEFramer(body)
}

// The webhook secret and URL that inbox event subscriptions use in tests.
const (
	MCPEventsSecret = "whsec_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	MCPEventsURL    = "https://example.com/events?route=inbox"
)

// ReceivedPost is one non-challenge POST that reached the test receiver.
type ReceivedPost struct {
	Type      string
	ID        string
	Signature string
	ErrorName string
}

// PostRecorder records the POSTs that reach a webhook receiver.
type PostRecorder struct {
	mu    sync.Mutex
	posts []ReceivedPost
}

func (r *PostRecorder) add(post ReceivedPost) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.posts = append(r.posts, post)
}

// All returns a copy of the recorded POSTs.
func (r *PostRecorder) All() []ReceivedPost {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]ReceivedPost(nil), r.posts...)
}

// MCPEventsWebhookRecording returns a webhook client whose receiver answers
// challenges. It records every other POST into recorder when that is set.
func MCPEventsWebhookRecording(t *testing.T, recorder *PostRecorder) *mcpevents.WebhookClient {
	t.Helper()
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Type      string `json:"type"`
			Challenge string `json:"challenge"`
			Error     struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.UnmarshalRead(r.Body, &body)
		if body.Type != "verification" && recorder != nil {
			recorder.add(ReceivedPost{Type: body.Type, ID: r.Header.Get("Webhook-Id"), Signature: r.Header.Get("Webhook-Signature"), ErrorName: body.Error.Message})
		}
		_ = json.MarshalWrite(w, map[string]string{"challenge": body.Challenge})
	}))
	t.Cleanup(receiver.Close)
	roots := x509.NewCertPool()
	roots.AddCert(receiver.Certificate())
	return mcpevents.NewWebhookClient(mcpevents.WebhookOptions{
		Resolve: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
		},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, receiver.Listener.Addr().String())
		},
		RootCAs: roots,
	})
}

// DoctorSink is a hook sink that counts reads of its diagnostics.
type DoctorSink struct{ Reads atomic.Int32 }

// Enqueue drops the event.
func (*DoctorSink) Enqueue(db.Event) {}

// Diagnostics counts the read and reports an available sink without hooks.
func (s *DoctorSink) Diagnostics() diagnostics.Hooks {
	s.Reads.Add(1)
	return diagnostics.Hooks{Available: true, Hooks: []diagnostics.Hook{}}
}

// CaptureHookSink records the events that would run hooks.
type CaptureHookSink struct {
	Events []db.Event
}

// Enqueue records evt.
func (s *CaptureHookSink) Enqueue(evt db.Event) {
	s.Events = append(s.Events, evt)
}

// AssertNoReceive asserts that no StreamMsg arrives on ch within the timeout.
// A delivery is reported via t.Fatalf, surfacing the offending message.
func AssertNoReceive(t *testing.T, ch <-chan httpd.StreamMsg, timeout time.Duration, label string) {
	t.Helper()
	select {
	case got := <-ch:
		t.Fatalf("%s: unexpected delivery %+v", label, got)
	case <-time.After(timeout):
	}
}

// AssertChannelClosed waits up to timeout for ch to be closed, draining any
// values delivered in the meantime. Any value received before the close is
// discarded — callers that care about delivered values should drain explicitly.
func AssertChannelClosed(t *testing.T, ch <-chan httpd.StreamMsg, timeout time.Duration, label string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-time.After(remaining):
		}
	}
	stacktest.Dump(t)
	t.Fatalf("%s: channel was not closed within %s", label, timeout)
}

// BroadcastEvent constructs a synthetic issue.created event with the given
// IDs and broadcasts it through b.
func BroadcastEvent(b *httpd.EventBroadcaster, projectID, eventID int64) {
	b.Broadcast(httpd.NewEventMsg(projectID, db.Event{
		ID: eventID, ProjectID: projectID, Type: "issue.created",
	}))
}
