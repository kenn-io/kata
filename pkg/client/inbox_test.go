package client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWatchInboxInitialSnapshot(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"recipient":"reader","requests":[]}`))
	}))
	t.Cleanup(server.Close)
	c, err := NewWithHTTPClient(server.URL, server.Client())
	require.NoError(t, err)
	for inbox, err := range c.WatchInbox(t.Context(), WatchInboxOptions{For: "reader"}) {
		require.NoError(t, err)
		require.Equal(t, "reader", inbox.Recipient)
		break
	}
}

func TestWatchInboxResetAndDuplicatePages(t *testing.T) {
	var streams atomic.Int32
	pagesDone := make(chan struct{}, 2)
	cursors := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events/stream" {
			streams.Add(1)
			cursors <- r.Header.Get("Last-Event-ID")
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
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
			_, _ = io.WriteString(w, `{"recipient":"reader","requests":[{"issue_uid":"one"}],"next_cursor":"next"}`)
			return
		}
		_, _ = io.WriteString(w, `{"recipient":"reader","requests":[{"issue_uid":"one"}],"oversized":["p#large"]}`)
		pagesDone <- struct{}{}
	}))
	t.Cleanup(server.Close)
	c, err := NewWithHTTPClient(server.URL, server.Client())
	require.NoError(t, err)
	var snapshots []Inbox
	for inbox, err := range c.WatchInbox(t.Context(), WatchInboxOptions{For: "reader"}) {
		if err != nil {
			require.ErrorContains(t, err, "repeatedly reset")
			break
		}
		snapshots = append(snapshots, inbox)
	}
	require.Len(t, snapshots, 1)
	require.Len(t, snapshots[0].Requests, 1)
	require.Equal(t, []string{"p#large"}, snapshots[0].Oversized)
	require.EqualValues(t, 2, streams.Load())
	require.Empty(t, <-cursors)
	require.Equal(t, "42", <-cursors)
}

func TestWatchInboxReportsStreamEnd(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"recipient":"reader","requests":[]}`)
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
	for _, err := range c.WatchInbox(t.Context(), WatchInboxOptions{For: "reader"}) {
		require.Error(t, err)
		require.Equal(t, http.StatusForbidden, StatusCode(err))
	}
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
		_, _ = io.WriteString(w, `{"recipient":"reader","requests":[]}`)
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
			_, _ = io.WriteString(w, `{"recipient":"reader","requests":[]}`)
			return
		}
		_, _ = io.WriteString(w, `{"recipient":"reader","requests":[{"issue_uid":"one"}]}`)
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
