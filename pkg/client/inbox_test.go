package client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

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
		if len(snapshots) == 2 {
			break
		}
	}
	require.Len(t, snapshots, 2)
	require.Len(t, snapshots[0].Requests, 2)
	require.Equal(t, []string{"p#large"}, snapshots[0].Oversized)
	require.Equal(t, "changed", snapshots[1].Requests[1].IssueUID)
	require.EqualValues(t, 3, streams.Load())
	require.Empty(t, <-cursors)
	require.Equal(t, "42", <-cursors)
	require.Equal(t, "42", <-cursors)
}

func TestWatchInboxCancelDuringResetBackoff(t *testing.T) {
	var streams atomic.Int32
	disconnected := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events/stream" {
			streams.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "id: 42\nevent: sync.reset_required\ndata: {\"reset_after_id\":42}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			disconnected <- struct{}{}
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
	finished := make(chan error, 1)
	go func() {
		for _, err := range c.WatchInbox(ctx, WatchInboxOptions{For: "reader"}) {
			if err != nil {
				finished <- err
				return
			}
		}
	}()
	for range 2 {
		select {
		case <-disconnected:
		case <-time.After(10 * time.Second):
			t.Fatal("stream was not released")
		}
	}
	select {
	case err := <-finished:
		t.Fatalf("watch stopped before cancellation: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	require.EqualValues(t, 2, streams.Load(), "reconnect must be delayed")
	cancel()
	select {
	case err := <-finished:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Fatal("cancellation did not interrupt backoff")
	}
}

func TestWatchInboxReportsStreamEnd(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"recipient":"reader","requests":[],"complete":true,"truncated":false}`)
	}))
	t.Cleanup(server.Close)
	c, err := NewWithHTTPClient(server.URL, server.Client())
	require.NoError(t, err)
	count := 0
	for _, err := range c.WatchInbox(t.Context(), WatchInboxOptions{For: "reader"}) {
		if err != nil {
			require.ErrorIs(t, err, ErrEventStreamEnded)
			break
		}
		count++
	}
	require.Equal(t, 1, count)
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
