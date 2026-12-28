package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	kataclient "go.kenn.io/kata/pkg/client"
)

// TestSSEParser_DecodeEventReceived: a well-formed frame's payload is
// decoded into eventReceivedMsg with type+projectID+issueNumber.
func TestSSEParser_DecodeEventReceived(t *testing.T) {
	body := []byte(`{
		"type":"issue.created",
		"project_id":7,
		"project_uid":"01JZ0000000000000000000002",
		"issue_short_id":"42aa",
		"issue_uid":"01JZ0000000000000000000001"
	}`)
	got := decodeEventReceived(kataclient.Event{Data: body})
	if got.eventType != "issue.created" {
		t.Fatalf("eventType = %q, want issue.created", got.eventType)
	}
	if got.projectID != 7 {
		t.Fatalf("projectID = %d, want 7", got.projectID)
	}
	if got.issueShortID != "42aa" {
		t.Fatalf("issueShortID = %q, want 42aa", got.issueShortID)
	}
	if got.projectUID != "01JZ0000000000000000000002" {
		t.Fatalf("projectUID = %q", got.projectUID)
	}
	if got.issueUID != "01JZ0000000000000000000001" {
		t.Fatalf("issueUID = %q", got.issueUID)
	}
}

// TestSSEParser_DecodeEventReceived_MissingIssueShortID: an envelope
// without issue_short_id falls through as empty (no panic on a nil
// pointer).
func TestSSEParser_DecodeEventReceived_MissingIssueShortID(t *testing.T) {
	body := []byte(`{"type":"sync.reset_required","project_id":7}`)
	got := decodeEventReceived(kataclient.Event{Data: body})
	if got.issueShortID != "" {
		t.Fatalf("issueShortID = %q, want empty (missing)", got.issueShortID)
	}
}

func TestSSEParser_LinkPayloadType(t *testing.T) {
	body := []byte(`{
		"type":"issue.linked",
		"project_id":7,
		"issue_short_id":"43bb",
		"related_issue_uid":"01JZ0000000000000000000004",
		"payload":{
			"type":"parent",
			"from_short_id":"43bb",
			"to_short_id":"42aa",
			"from_uid":"01JZ0000000000000000000001",
			"to_uid":"01JZ0000000000000000000004"
		}
	}`)
	got := decodeEventReceived(kataclient.Event{Data: body})
	if got.eventType != "issue.linked" {
		t.Fatalf("eventType = %q, want issue.linked", got.eventType)
	}
	if got.link == nil {
		t.Fatal("link payload was not decoded")
	}
	if got.link.Type != "parent" || got.link.FromShortID != "43bb" || got.link.ToShortID != "42aa" {
		t.Fatalf("link payload = %+v, want parent 43bb->42aa", got.link)
	}
	if got.relatedIssueUID != "01JZ0000000000000000000004" {
		t.Fatalf("relatedIssueUID = %q", got.relatedIssueUID)
	}
	if got.link.FromIssueUID != "01JZ0000000000000000000001" ||
		got.link.ToIssueUID != "01JZ0000000000000000000004" {
		t.Fatalf("link payload UIDs = %+v", got.link)
	}
}

func TestSSEParser_CommentEditedPayloadUID(t *testing.T) {
	body := []byte(`{
		"type":"issue.comment_edited",
		"project_id":7,
		"issue_uid":"source-issue",
		"payload":{"comment_uid":"edited-comment"}
	}`)
	got := decodeEventReceived(kataclient.Event{Data: body})
	if got.commentUID != "edited-comment" {
		t.Fatalf("commentUID = %q, want edited-comment", got.commentUID)
	}
}

// TestSSEParser_LinkPayloadDecodesDaemonWireShape pins that the TUI
// linkPayload decoder reads the daemon's emitted UID field names
// (`from_uid` / `to_uid` — see queries_links.go::CreateLinkAndEvent and
// DeleteLinkAndEvent). Earlier the struct's JSON tags spelled
// `from_issue_uid` / `to_issue_uid`, so both UIDs decoded as empty
// strings and parentLinkEndpointUIDs lost the (from, to) pair the
// detail-pane refetch logic needs to invalidate the OTHER endpoint of
// a parent transition.
func TestSSEParser_LinkPayloadDecodesDaemonWireShape(t *testing.T) {
	body := []byte(`{
		"type":"issue.unlinked",
		"project_id":7,
		"issue_short_id":"43bb",
		"payload":{
			"type":"blocks",
			"from_short_id":"43bb",
			"to_short_id":"42aa",
			"from_uid":"01JZ0000000000000000000001",
			"to_uid":"01JZ0000000000000000000002"
		}
	}`)
	got := decodeEventReceived(kataclient.Event{Data: body})
	if got.link == nil {
		t.Fatal("link payload was not decoded")
	}
	if got.link.FromIssueUID != "01JZ0000000000000000000001" {
		t.Errorf("FromIssueUID = %q, want 01JZ0000000000000000000001 (decoded from from_uid)", got.link.FromIssueUID)
	}
	if got.link.ToIssueUID != "01JZ0000000000000000000002" {
		t.Errorf("ToIssueUID = %q, want 01JZ0000000000000000000002 (decoded from to_uid)", got.link.ToIssueUID)
	}
}

// TestSSE_StreamForwardsMessages drives readSSEStream against an
// httptest.Server emitting two frames and asserts both arrive on the
// channel as the matching tea.Msg variants. The first message is the
// sseConnected status (deferred until the first frame arrives); the two
// frames follow. Last-Event-ID is omitted on the first connect.
func TestSSE_StreamForwardsMessages(t *testing.T) {
	srv := newSSEMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Last-Event-ID") != "" {
			t.Errorf("Last-Event-ID set on first connect: %q",
				r.Header.Get("Last-Event-ID"))
		}
		writeSSEFrame(t, w, 1, "issue.created",
			`{"type":"issue.created","project_id":7}`)
		writeSSEFrame(t, w, 2, "sync.reset_required",
			`{"reset_after_id":2}`)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	ch := make(chan tea.Msg, 4)
	var lastID int64
	connected, _ := readSSEStream(ctx, srv.Client(), srv.URL, nil, 0, ch, &lastID, nil)
	if !connected {
		t.Fatal("connected = false, want true")
	}
	if lastID != 2 {
		t.Fatalf("lastID = %d, want 2", lastID)
	}
	gotStatus := drainOne(t, ch)
	if st, ok := gotStatus.(sseStatusMsg); !ok {
		t.Fatalf("first msg = %T, want sseStatusMsg", gotStatus)
	} else if st.state != sseConnected {
		t.Fatalf("sseStatusMsg.state = %v, want sseConnected", st.state)
	}
	gotEvent := drainOne(t, ch)
	if ev, ok := gotEvent.(eventReceivedMsg); !ok {
		t.Fatalf("second msg = %T, want eventReceivedMsg", gotEvent)
	} else if ev.projectID != 7 {
		t.Fatalf("eventReceivedMsg.projectID = %d, want 7", ev.projectID)
	}
	gotReset := drainOne(t, ch)
	if _, ok := gotReset.(resetRequiredMsg); !ok {
		t.Fatalf("third msg = %T, want resetRequiredMsg", gotReset)
	}
}

// TestSSE_NoConnectedStatusBeforeFirstFrame drives readSSEStream against
// a server that returns 200 OK and immediately closes with no frames.
// Asserts that no sseConnected status is ever pushed — the only message
// the channel sees on this connection is what the caller emits. This
// regression-locks Fix I1: a flapping daemon must not flicker
// connected ↔ reconnecting between frame-less retries.
func TestSSE_NoConnectedStatusBeforeFirstFrame(t *testing.T) {
	srv := newSSEMockServer(t, func(_ http.ResponseWriter, _ *http.Request) {
		// Return immediately — body closes with no frames.
	})

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	ch := make(chan tea.Msg, 4)
	var lastID int64
	connected, _ := readSSEStream(ctx, srv.Client(), srv.URL, nil, 0, ch, &lastID, nil)
	if connected {
		t.Fatal("connected = true, want false (no frames arrived)")
	}
	select {
	case msg := <-ch:
		t.Fatalf("expected no message, got %T = %+v", msg, msg)
	default:
		// Expected: no message on the channel.
	}
}

// TestSSE_ReconnectSendsLastEventID drives startSSE through one frame,
// ends the response, and verifies the second connection request
// carries Last-Event-ID matching the last frame seen on the first.
// Fake time and in-memory streams run the real reconnect backoff without
// waiting for it.
func TestSSE_ReconnectSendsLastEventID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var connects int
		secondHeader := make(chan string, 1)
		hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			connects++
			if connects == 1 {
				// The body ends after one frame, which drops the connection.
				frame := formatSSEFrame(5, "issue.created",
					`{"type":"issue.created","project_id":7}`)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(frame))}, nil
			}
			if connects == 2 {
				secondHeader <- r.Header.Get("Last-Event-ID")
			}
			// Hold the stream open until the test cancels.
			reader, writer := io.Pipe()
			go func() {
				<-r.Context().Done()
				_ = writer.Close()
			}()
			return &http.Response{StatusCode: http.StatusOK, Body: reader}, nil
		})}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ch := make(chan tea.Msg, 8)
		done := make(chan struct{})
		go func() {
			startSSE(ctx, hc, "http://kata.invalid", nil, ch)
			close(done)
		}()

		// Wait for the first event to arrive.
		for {
			if _, ok := drainOne(t, ch).(eventReceivedMsg); ok {
				break
			}
		}
		// The second connect arrives after the reconnect backoff, which is
		// 1s before jitter, and carries Last-Event-ID: 5.
		select {
		case <-time.After(4 * time.Second):
			t.Fatal("second connect never arrived")
		case hdr := <-secondHeader:
			if hdr != "5" {
				t.Fatalf("Last-Event-ID on reconnect = %q, want 5", hdr)
			}
		}
		cancel()
		<-done
	})
}

// A reconnect inside the grace period must suppress the reconnecting badge.
// Use fake time and in-memory streams so scheduler and HTTP delays cannot
// turn the intended fast recovery into a long outage.
func TestSSE_GracePeriod_FastReconnect_NoReconnectingBadge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		savedBackoff := initialReconnectBackoff
		initialReconnectBackoff = 100 * time.Millisecond // Even maximum jitter stays inside the grace period.
		t.Cleanup(func() { initialReconnectBackoff = savedBackoff })

		var connects int
		hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			connects++
			frame := formatSSEFrame(int64(connects), "issue.created",
				`{"type":"issue.created","project_id":7}`)
			body := io.NopCloser(strings.NewReader(frame))
			if connects > 1 {
				reader, writer := io.Pipe()
				body = reader
				go func() {
					defer func() { _ = writer.Close() }()
					_, _ = io.WriteString(writer, frame)
					<-r.Context().Done()
				}()
			}
			return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
		})}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ch := make(chan tea.Msg, 16)
		done := make(chan struct{})
		go func() {
			startSSE(ctx, hc, "http://kata.invalid", nil, ch)
			close(done)
		}()

		for sawEvents := 0; sawEvents < 2; {
			switch msg := drainOne(t, ch).(type) {
			case eventReceivedMsg:
				sawEvents++
			case sseStatusMsg:
				if msg.state == sseReconnecting {
					t.Fatal("reconnecting badge appeared during fast recovery")
				}
			}
		}
		time.Sleep(reconnectStatusGrace)
		synctest.Wait()
		select {
		case msg := <-ch:
			t.Fatalf("unexpected message after recovery: %T = %+v", msg, msg)
		default:
		}
		cancel()
		<-done
	})
}

// TestSSE_GracePeriod_TimerVsConnectIsRaceFree drives startSSE with a
// very short grace so the timer is forced to fire nearly simultaneously
// with the recovery on every cycle. The invariant under test: the
// terminal sseStatusMsg observed for any outage must be sseConnected,
// never sseReconnecting. Pre-lock the goroutine could send
// sseReconnecting *after* sseConnected when the timer's check-then-send
// straddled publishConnected; with the mutex the timer either bails
// (hasConnected was already set) or sends sseReconnecting before
// sseConnected and channel ordering preserves the correct final state.
//
// Run under -race -count=N for additional confidence.
func TestSSE_GracePeriod_TimerVsConnectIsRaceFree(t *testing.T) {
	saved := reconnectStatusGrace
	reconnectStatusGrace = 1 * time.Millisecond
	t.Cleanup(func() { reconnectStatusGrace = saved })
	savedBackoff := initialReconnectBackoff
	initialReconnectBackoff = 10 * time.Millisecond
	t.Cleanup(func() { initialReconnectBackoff = savedBackoff })

	// Server flaps: even-numbered connects send a frame, odd-numbered
	// close immediately. Two consecutive cycles cover the full
	// disconnect → grace-fires → reconnect-with-frame path.
	const cycles = 3
	var connects atomic.Int32
	srv := newSSEMockServer(t, func(w http.ResponseWriter, _ *http.Request) {
		n := connects.Add(1)
		if n%2 == 1 {
			return
		}
		writeSSEFrame(t, w, int64(n), "issue.created",
			`{"type":"issue.created","project_id":7}`)
	})

	ctx, cancel := context.WithCancel(t.Context())
	ch := make(chan tea.Msg, 256)
	done := make(chan struct{})
	go func() {
		startSSE(ctx, srv.Client(), srv.URL, nil, ch)
		close(done)
	}()

	// Track the last sseStatusMsg observed at any point and the count
	// of frames so we know when enough cycles have completed.
	var lastStatus sseConnState
	var sawStatus bool
	deadline := time.After(20 * time.Second)
	frames := 0
	for frames < cycles {
		select {
		case <-deadline:
			t.Fatalf("only saw %d frames, want %d", frames, cycles)
		case msg := <-ch:
			switch m := msg.(type) {
			case eventReceivedMsg:
				frames++
			case sseStatusMsg:
				lastStatus = m.state
				sawStatus = true
			}
		}
	}
	cancel()
	<-done

	// Drain anything still buffered so the last observation is current.
	for {
		select {
		case msg := <-ch:
			if st, ok := msg.(sseStatusMsg); ok {
				lastStatus = st.state
				sawStatus = true
			}
		default:
			goto done
		}
	}
done:
	if !sawStatus {
		t.Fatal("no sseStatusMsg observed; expected at least one transition")
	}
	// The terminal state observed for the run must be sseConnected:
	// every reconnect completed before the run ended. A pre-lock build
	// could leave the terminal state at sseReconnecting if the timer's
	// send raced past publishConnected's send.
	if lastStatus != sseConnected {
		t.Fatalf("terminal sseStatusMsg = %v, want sseConnected (race fix regression)", lastStatus)
	}
}

// TestSSE_GracePeriod_LongOutage_SurfacesBadge verifies that a sustained
// outage (no productive reconnect within the grace window) does push
// sseReconnecting to the channel, and that recovery pushes sseConnected.
// Fake time and in-memory streams run the real grace period and reconnect
// backoff without waiting for them.
func TestSSE_GracePeriod_LongOutage_SurfacesBadge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ready atomic.Bool
		hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if !ready.Load() {
				// An empty body ends the stream before any frame.
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			}
			reader, writer := io.Pipe()
			go func() {
				defer func() { _ = writer.Close() }()
				_, _ = io.WriteString(writer, formatSSEFrame(1, "issue.created",
					`{"type":"issue.created","project_id":7}`))
				<-r.Context().Done()
			}()
			return &http.Response{StatusCode: http.StatusOK, Body: reader}, nil
		})}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ch := make(chan tea.Msg, 16)
		done := make(chan struct{})
		go func() {
			startSSE(ctx, hc, "http://kata.invalid", nil, ch)
			close(done)
		}()

		waitForState := func(want sseConnState) {
			t.Helper()
			deadline := time.After(5 * time.Second)
			for {
				select {
				case <-deadline:
					t.Fatalf("did not observe sseStatusMsg{%v}", want)
				case msg := <-ch:
					if st, ok := msg.(sseStatusMsg); ok && st.state == want {
						return
					}
				}
			}
		}
		// First the badge should surface (grace fires, no productive reconnect yet).
		waitForState(sseReconnecting)
		// Flip the transport to ready; the next reconnect produces a frame and
		// pushes sseConnected.
		ready.Store(true)
		waitForState(sseConnected)
		cancel()
		<-done
	})
}

// drainOne reads the next message off ch with a deadline so a stuck
// channel surfaces as a test failure rather than a hang.
func drainOne(t *testing.T, ch <-chan tea.Msg) tea.Msg {
	t.Helper()
	select {
	case msg := <-ch:
		return msg
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE message")
	}
	return nil
}

// TestSSE_StreamRequest_SingleProjectAddsQuery: project scope adds the
// query param; lastID > 0 sets Last-Event-ID.
func TestSSE_StreamRequest_SingleProjectAddsQuery(t *testing.T) {
	pid := int64(7)
	var req *http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req = r.Clone(r.Context())
		w.Header().Set("Content-Type", "text/event-stream")
	}))
	defer server.Close()
	var cursor int64
	_, err := readSSEStream(t.Context(), server.Client(), server.URL, &pid, 9, make(chan tea.Msg, 1), &cursor, nil)
	if !errors.Is(err, kataclient.ErrEventStreamEnded) {
		t.Fatalf("stream: %v", err)
	}
	if !strings.Contains(req.URL.RawQuery, "project_id=7") {
		t.Fatalf("URL = %s, want project_id=7", req.URL.String())
	}
	if got := req.Header.Get("Last-Event-ID"); got != "9" {
		t.Fatalf("Last-Event-ID = %q, want 9", got)
	}
}

// TestSSE_OversizedFrameRefetchesAndResumesAfterIt: a frame over the client's
// size cap must not end the stream at the same cursor, or the daemon replays it
// forever. The TUI treats it like sync.reset_required and keeps reading.
func TestSSE_OversizedFrameRefetchesAndResumesAfterIt(t *testing.T) {
	huge := strings.Repeat("x", 9<<20)
	srv := newSSEMockServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeSSEFrame(t, w, 1, "issue.created", `{"type":"issue.created","project_id":7}`)
		writeSSEFrame(t, w, 2, "issue.created", `{"type":"issue.created","body":"`+huge+`"}`)
		writeSSEFrame(t, w, 3, "issue.created", `{"type":"issue.created","project_id":9}`)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ch := make(chan tea.Msg, 8)
	var lastID int64
	_, err := readSSEStream(ctx, srv.Client(), srv.URL, nil, 0, ch, &lastID, nil)
	if !errors.Is(err, kataclient.ErrEventStreamEnded) {
		t.Fatalf("stream: %v, want the stream to end normally", err)
	}
	if lastID != 3 {
		t.Fatalf("lastID = %d, want 3 (resume after the frames read, not at the oversized one)", lastID)
	}
	_ = drainOne(t, ch) // sseConnected
	if ev, ok := drainOne(t, ch).(eventReceivedMsg); !ok || ev.projectID != 7 {
		t.Fatalf("first frame not forwarded: %+v", ev)
	}
	if msg := drainOne(t, ch); msg != (resetRequiredMsg{}) {
		t.Fatalf("oversized frame = %T, want resetRequiredMsg", msg)
	}
	if ev, ok := drainOne(t, ch).(eventReceivedMsg); !ok || ev.projectID != 9 {
		t.Fatalf("frame after the oversized one not forwarded: %+v", ev)
	}
}

// formatSSEFrame builds a well-formed SSE frame: id + event + data
// terminated by a blank line. Parser tests use this instead of raw string
// concatenation so a missing newline can't masquerade as a real bug.
func formatSSEFrame(id int64, event, data string) string {
	return fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", id, event, data)
}

// writeSSEFrame writes a well-formed SSE frame to w and flushes. Mock SSE
// handlers compose calls to this rather than juggling io.WriteString plus
// the http.Flusher cast.
func writeSSEFrame(t *testing.T, w http.ResponseWriter, id int64, event, data string) {
	t.Helper()
	if _, err := io.WriteString(w, formatSSEFrame(id, event, data)); err != nil {
		t.Fatalf("write sse frame: %v", err)
	}
	w.(http.Flusher).Flush()
}

// newSSEMockServer wraps httptest.NewServer with the boilerplate every SSE
// test repeats: Content-Type: text/event-stream + 200 OK before delegating
// to handler. The server is closed via t.Cleanup.
func newSSEMockServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// After a reset the daemon can accept the replay cursor and stay idle.
// The handshake alone must clear the reconnecting badge without a new event.
func TestSSE_IdleHandshakeClearsReconnectingAfterReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ready atomic.Bool
		projectID := int64(7)
		const gen = uint64(5)
		hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.Header.Get("Last-Event-ID") {
			case "":
				frame := formatSSEFrame(42, "sync.reset_required", `{"reset_after_id":42}`)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(frame))}, nil
			case "42":
				if !ready.Load() {
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				}
			default:
				t.Errorf("Last-Event-ID on reconnect = %q, want 42", r.Header.Get("Last-Event-ID"))
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			}
			reader, writer := io.Pipe()
			go func() {
				defer func() { _ = writer.Close() }()
				_, _ = io.WriteString(writer, ": connected\n\n: keepalive\n\n")
				<-r.Context().Done()
			}()
			return &http.Response{StatusCode: http.StatusOK, Body: reader}, nil
		})}

		ctx, cancel := context.WithCancel(t.Context())
		ch := make(chan tea.Msg, 8)
		done := make(chan struct{})
		go func() {
			startSSEForConnection(ctx, hc, "http://kata.invalid", &projectID, ch, gen, 0)
			close(done)
		}()
		defer func() {
			cancel()
			<-done
		}()

		for _, want := range []tea.Msg{
			sseStatusMsg{gen: gen, state: sseConnected},
			resetRequiredMsg{gen: gen},
			sseStatusMsg{gen: gen, state: sseReconnecting},
		} {
			if got := drainOne(t, ch); got != want {
				t.Fatalf("message = %#v, want %#v", got, want)
			}
		}

		ready.Store(true)
		want := sseStatusMsg{gen: gen, state: sseConnected}
		select {
		case got := <-ch:
			if got != want {
				t.Fatalf("message after idle handshake = %#v, want %#v", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("healthy idle stream did not clear reconnecting")
		}
		synctest.Wait()
		select {
		case got := <-ch:
			t.Fatalf("handshake/keepalive produced unexpected message %#v", got)
		default:
		}
	})
}
