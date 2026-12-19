package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWatchInboxDeliversFrameBeforeStreamEnd(t *testing.T) {
	for _, tc := range []struct {
		name          string
		frame         string
		wantSnapshots int
	}{
		{name: "frame before EOF", frame: "id: 1\nevent: issue.updated\ndata: {}\n\n", wantSnapshots: 2},
		{name: "bare EOF", wantSnapshots: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				for range 100 {
					var reads int
					transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
						body := tc.frame
						if r.URL.Path != "/api/v1/events/stream" {
							reads++
							body = `{"recipient":"reader","requests":[],"complete":true,"truncated":false}`
							if reads > 1 {
								body = `{"recipient":"reader","requests":[{"issue_uid":"changed"}],"complete":true,"truncated":false}`
							}
						}
						return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
					})
					c, err := NewWithHTTPClient("http://example.test", &http.Client{Transport: transport})
					require.NoError(t, err)
					var snapshots []Inbox
					var terminal error
					for inbox, err := range c.WatchInbox(t.Context(), WatchInboxOptions{For: "reader"}) {
						if err != nil {
							terminal = err
							break
						}
						snapshots = append(snapshots, inbox)
						if len(snapshots) == 1 {
							// Let the reader finish before selecting.
							synctest.Wait()
						}
					}
					require.ErrorIs(t, terminal, ErrEventStreamEnded)
					require.Len(t, snapshots, tc.wantSnapshots)
					require.Equal(t, tc.wantSnapshots, reads)
					if tc.wantSnapshots == 2 {
						require.Equal(t, "changed", snapshots[1].Requests[0].IssueUID)
					}
				}
			})
		})
	}
}

func TestWatchInboxOversizedCandidateWakesAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer writer.Close()
		transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := io.ReadCloser(io.NopCloser(strings.NewReader(`{"recipient":"reader","requests":[],"oversized":["p#large"],"complete":true,"truncated":false}`)))
			if r.URL.Path == "/api/v1/events/stream" {
				body = reader
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}, nil
		})
		c, err := NewWithHTTPClient("http://example.test", &http.Client{Transport: transport})
		require.NoError(t, err)
		var snapshots []Inbox
		for inbox, err := range c.WatchInbox(t.Context(), WatchInboxOptions{For: "reader"}) {
			require.NoError(t, err)
			snapshots = append(snapshots, inbox)
			if len(snapshots) == 2 {
				break
			}
			go func() {
				_, _ = io.WriteString(writer, "id: 1\nevent: issue.updated\ndata: {}\n\n")
				_ = writer.Close()
			}()
		}
		require.Equal(t, []string{"p#large"}, snapshots[0].Oversized)
		require.Equal(t, snapshots[0], snapshots[1])
	})
}

func TestWatchInboxRetriesBoundedPages(t *testing.T) {
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		queries = append(queries, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		cursor := r.URL.Query().Get("cursor")
		limit := r.URL.Query().Get("limit")
		if (cursor == "" && limit != "25") || (cursor != "" && limit != "12") {
			_, _ = io.WriteString(w, `{"padding":"`+strings.Repeat("x", 512)+`"}`)
			return
		}
		if cursor == "" {
			_, _ = io.WriteString(w, `{"recipient":"reader","requests":[{"issue_uid":"one"}],"complete":false,"truncated":true,"next_cursor":"next"}`)
			return
		}
		_, _ = io.WriteString(w, `{"recipient":"reader","requests":[{"issue_uid":"two"}],"complete":true,"truncated":false}`)
	}))
	t.Cleanup(server.Close)
	c, err := NewWithHTTPClient(server.URL, server.Client())
	require.NoError(t, err)
	for inbox, err := range c.WithResponseLimit(256).WatchInbox(t.Context(), WatchInboxOptions{For: "reader"}) {
		require.NoError(t, err)
		require.Len(t, inbox.Requests, 2)
		break
	}
	require.Len(t, queries, 5)
	require.Contains(t, queries[0], "limit=100")
	require.Contains(t, queries[3], "cursor=next")
	require.Contains(t, queries[4], "cursor=next")
}

func TestWatchInboxConsumerPanicClosesStream(t *testing.T) {
	disconnected := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(disconnected)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"recipient":"reader","requests":[],"complete":true,"truncated":false}`)
	}))
	t.Cleanup(server.Close)
	c, err := NewWithHTTPClient(server.URL, server.Client())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.Panics(t, func() {
		for range c.WatchInbox(ctx, WatchInboxOptions{For: "reader"}) {
			panic("consumer panic")
		}
	})
	select {
	case <-disconnected:
	case <-time.After(10 * time.Second):
		t.Fatal("consumer panic leaked stream")
	}
}

func TestWatchInboxResetAndPages(t *testing.T) {
	var streams atomic.Int32
	pagesDone := make(chan struct{}, 3)
	cursors := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events/stream" {
			connection := streams.Add(1)
			cursors <- r.Header.Get("Last-Event-ID")
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			if connection == 3 {
				<-r.Context().Done()
				return
			}
			// Wait for the first page on each connection, so the reset cannot race
			// ahead of the initial snapshot.
			select {
			case <-pagesDone:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, "id: 42\nevent: sync.reset_required\ndata: {\"reset_after_id\":42}\n\n")
			w.(http.Flusher).Flush()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("cursor") == "" {
			_, _ = io.WriteString(w, `{"recipient":"reader","requests":[{"issue_uid":"one"}],"complete":false,"truncated":true,"next_cursor":"next"}`)
			return
		}
		if streams.Load() >= 3 {
			_, _ = io.WriteString(w, `{"recipient":"reader","requests":[{"issue_uid":"changed"}],"oversized":["p#large"],"complete":true,"truncated":false}`)
		} else {
			_, _ = io.WriteString(w, `{"recipient":"reader","requests":[{"issue_uid":"two"}],"oversized":["p#large"],"complete":true,"truncated":false}`)
		}
		pagesDone <- struct{}{}
	}))
	t.Cleanup(server.Close)
	c, err := NewWithHTTPClient(server.URL, server.Client())
	require.NoError(t, err)
	var snapshots []Inbox
	for inbox, err := range c.WatchInbox(t.Context(), WatchInboxOptions{For: "reader"}) {
		require.NoError(t, err)
		snapshots = append(snapshots, inbox)
		if len(snapshots) == 3 {
			break
		}
	}
	require.Len(t, snapshots, 3)
	require.Len(t, snapshots[0].Requests, 2)
	require.Equal(t, []string{"p#large"}, snapshots[0].Oversized)
	require.Equal(t, "changed", snapshots[2].Requests[1].IssueUID)
	require.EqualValues(t, 3, streams.Load())
	require.Empty(t, <-cursors)
	require.Equal(t, "42", <-cursors)
	require.Equal(t, "42", <-cursors)
}

func TestWatchInboxCancelDuringResetBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var streams int
		transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := `{"recipient":"reader","requests":[],"complete":true,"truncated":false}`
			if r.URL.Path == "/api/v1/events/stream" {
				streams++
				if streams > 2 {
					return nil, errors.New("unexpected third stream: repeated reset was not delayed")
				}
				body = "id: 42\nevent: sync.reset_required\ndata: {\"reset_after_id\":42}\n\n"
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		c, err := NewWithHTTPClient("http://example.test", &http.Client{Transport: transport})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		finished := make(chan error, 1)
		go func() {
			for _, err := range c.WatchInbox(ctx, WatchInboxOptions{For: "reader"}) {
				if err != nil {
					finished <- err
					return
				}
			}
		}()
		synctest.Wait()
		require.Equal(t, 2, streams, "reconnect must be delayed")
		select {
		case err := <-finished:
			t.Fatalf("watch stopped before cancellation: %v", err)
		default:
		}
		cancel()
		require.ErrorIs(t, <-finished, context.Canceled)
	})
}

func TestWatchInboxReportsReadError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		http.Error(w, "no", http.StatusForbidden)
	}))
	t.Cleanup(server.Close)
	c, err := NewWithHTTPClient(server.URL, server.Client())
	require.NoError(t, err)
	count := 0
	for _, err := range c.WatchInbox(t.Context(), WatchInboxOptions{For: "reader"}) {
		require.Error(t, err)
		require.Equal(t, http.StatusForbidden, StatusCode(err))
		count++
	}
	require.Equal(t, 1, count)
}

func TestWatchInboxCancellation(t *testing.T) {
	disconnected := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(disconnected)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"recipient":"reader","requests":[],"complete":true,"truncated":false}`)
	}))
	t.Cleanup(server.Close)
	c, err := NewWithHTTPClient(server.URL, server.Client())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var last error
	for _, err := range c.WatchInbox(ctx, WatchInboxOptions{For: "reader"}) {
		if err != nil {
			last = err
			break
		}
		cancel()
	}
	require.ErrorIs(t, last, context.Canceled)
	<-disconnected
}

func TestWatchInboxOversizedFrameWakesRead(t *testing.T) {
	lowerEventCap(t)
	send := make(chan struct{})
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			select {
			case <-send:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, "id: 1\nevent: issue.updated\ndata: "+strings.Repeat("x", 200)+"\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if reads.Add(1) == 1 {
			_, _ = io.WriteString(w, `{"recipient":"reader","requests":[],"complete":true,"truncated":false}`)
			return
		}
		_, _ = io.WriteString(w, `{"recipient":"reader","requests":[{"issue_uid":"one"}],"complete":true,"truncated":false}`)
	}))
	t.Cleanup(server.Close)
	c, err := NewWithHTTPClient(server.URL, server.Client())
	require.NoError(t, err)
	count := 0
	for inbox, err := range c.WatchInbox(t.Context(), WatchInboxOptions{For: "reader"}) {
		require.NoError(t, err)
		count++
		if count == 1 {
			require.Empty(t, inbox.Requests)
			close(send)
			continue
		}
		require.Len(t, inbox.Requests, 1)
		break
	}
	require.Equal(t, 2, count)
}

func TestReadInboxRejectsInvalidPagination(t *testing.T) {
	cases := []struct {
		name string
		page string
	}{
		{"incomplete without cursor", `{"complete":false,"truncated":true}`},
		{"incomplete without truncation", `{"complete":false,"truncated":false,"next_cursor":"next"}`},
		{"complete with truncation", `{"complete":true,"truncated":true,"next_cursor":"next"}`},
		{"complete with cursor", `{"complete":true,"truncated":false,"next_cursor":"next"}`},
		{"repeated cursor", `{"complete":false,"truncated":true,"next_cursor":"next"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.Header().Set("Content-Type", "application/json")
				if calls > 2 {
					_, _ = io.WriteString(w, `{"recipient":"reader","requests":[],"complete":true,"truncated":false}`)
					return
				}
				_, _ = io.WriteString(w, strings.TrimSuffix(tc.page, "}")+`,"recipient":"reader","requests":[]}`)
			}))
			t.Cleanup(server.Close)
			c, err := NewWithHTTPClient(server.URL, server.Client())
			require.NoError(t, err)
			_, err = c.readInbox(t.Context(), WatchInboxOptions{For: "reader"})
			require.ErrorContains(t, err, "check daemon compatibility")
		})
	}
}
