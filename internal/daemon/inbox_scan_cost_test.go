package daemon_test

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/testenv"
)

type inboxScanCounter struct {
	db.Storage
	mu    sync.Mutex
	scans map[string]int
}

func (s *inboxScanCounter) ListAllIssues(ctx context.Context, p db.ListAllIssuesParams) ([]db.Issue, error) {
	key := fmt.Sprintf("%d/other", p.ProjectID)
	if len(p.Meta) > 0 {
		key = fmt.Sprintf("%d/%s", p.ProjectID, p.Meta[0].Key)
	}
	s.mu.Lock()
	s.scans[key]++
	s.mu.Unlock()
	return s.Storage.ListAllIssues(ctx, p)
}
func (s *inboxScanCounter) counts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make(map[string]int, len(s.scans))
	for k, v := range s.scans {
		result[k] = v
	}
	return result
}

func TestInboxUnrelatedScanCostByBackend(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			var store db.Storage
			var err error
			if backend == "postgres" {
				dsn, cleanup := testenv.NewPostgresContainer(t, t.Context())
				t.Cleanup(cleanup)
				store, err = pgstore.Open(t.Context(), dsn)
			} else {
				store, err = sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "inbox.db"))
			}
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			counter := &inboxScanCounter{Storage: store, scans: map[string]int{}}
			broadcast := daemon.NewEventBroadcaster()
			service := daemon.NewServer(daemon.ServerConfig{DB: counter, Broadcaster: broadcast, StartedAt: time.Now().UTC()})
			t.Cleanup(func() { _ = service.Close() })
			server := httptest.NewServer(service.Handler())
			t.Cleanup(server.Close)
			first, err := store.CreateProject(t.Context(), "first-project")
			require.NoError(t, err)
			second, err := store.CreateProject(t.Context(), "second-project")
			require.NoError(t, err)
			issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: first.ID, Title: "request", Author: "sender"})
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			t.Cleanup(cancel)
			connect := func(recipient string, project int64) *bufio.Reader {
				t.Helper()
				path := fmt.Sprintf("%s/api/v1/events/stream?for=%s", server.URL, recipient)
				if project != 0 {
					path += fmt.Sprintf("&project_id=%d", project)
				}
				req, e := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
				require.NoError(t, e)
				req.Header.Set("Accept", "text/event-stream")
				resp, e := server.Client().Do(req)
				require.NoError(t, e)
				t.Cleanup(func() { _ = resp.Body.Close() })
				require.Equal(t, http.StatusOK, resp.StatusCode)
				reader := bufio.NewReader(resp.Body)
				require.Contains(t, scanCostFrame(t, reader), "connected")
				return reader
			}
			reader := connect("reader", first.ID)
			_ = connect("second", second.ID)
			_ = connect("third", 0)
			before := counter.counts()
			payload := fmt.Sprintf(`{"diff":{%q:{"from":null,"to":{"from":"sender","message":"other"}}}}`, notification.MetadataKey("other"))
			unrelated := daemon.NewEventMsg(first.ID, db.Event{ProjectID: first.ID, Type: "issue.metadata_updated", Payload: payload})
			for range 12 {
				broadcast.Broadcast(unrelated)
				time.Sleep(5 * time.Millisecond) // Space events to measure sequential work, not just burst coalescing.
			}
			sequential := counter.counts()
			for range 100 {
				broadcast.Broadcast(unrelated)
			}
			time.Sleep(50 * time.Millisecond) // Allow the deliberately separate burst to drain.
			burst := counter.counts()
			key := func(project int64, recipient string) string {
				return fmt.Sprintf("%d/%s", project, notification.MetadataKey(recipient))
			}
			for _, view := range []string{key(first.ID, "reader"), key(second.ID, "second"), key(0, "third")} {
				require.Positive(t, before[view], "each connected inbox must establish a baseline")
				t.Logf("%s sequential=%d burst=%d", view, sequential[view]-before[view], burst[view]-sequential[view])
				require.Equal(t, before[view], burst[view], "unrelated metadata must not rescan this inbox")
			}
			out, err := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "sender", Patch: map[string]jsontext.Value{notification.MetadataKey("reader"): jsontext.Value(`{"from":"sender","message":"visible"}`)}})
			require.NoError(t, err)
			require.True(t, out.Changed)
			broadcast.Broadcast(daemon.NewEventMsg(first.ID, out.Event))
			require.Equal(t, "event: inbox.changed\ndata: {}\n", scanCostFrame(t, reader))
		})
	}
}

func scanCostFrame(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	var out strings.Builder
	for {
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		if line == "\n" {
			return out.String()
		}
		out.WriteString(line)
	}
}

type inboxBlockingStore struct {
	db.Storage
	mu      sync.Mutex
	reads   int
	reached chan int
	gates   [2]chan struct{}
}

func (s *inboxBlockingStore) ListAllIssues(ctx context.Context, p db.ListAllIssuesParams) ([]db.Issue, error) {
	s.mu.Lock()
	s.reads++
	read := s.reads
	s.mu.Unlock()
	if read == 2 || read == 3 {
		s.reached <- read
		select {
		case <-s.gates[read-2]:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.Storage.ListAllIssues(ctx, p)
}

func TestInboxStreamOverflowResubscribesBeforeRebuild(t *testing.T) {
	var blocking *inboxBlockingStore
	env := testenv.New(t, func(cfg *daemon.ServerConfig) {
		blocking = &inboxBlockingStore{Storage: cfg.DB, reached: make(chan int, 2), gates: [2]chan struct{}{make(chan struct{}, 1), make(chan struct{}, 1)}}
		cfg.DB = blocking
	})
	pid := mkProject(t, env, "", "overflow")
	issue := mkIssue(t, env, pid, "Request")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, env.URL+"/api/v1/events/stream?for=reader", nil)
	require.NoError(t, err)
	request.Header.Set("Accept", "text/event-stream")
	response, err := env.HTTP.Do(request)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	reader := bufio.NewReader(response.Body)
	require.Contains(t, scanCostFrame(t, reader), "connected")
	waitRead := func(expected int) {
		t.Helper()
		select {
		case got := <-blocking.reached:
			require.Equal(t, expected, got)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	patch := func(message string) db.Event {
		t.Helper()
		raw := jsontext.Value(fmt.Sprintf(`{"from":"sender","message":%q}`, message))
		out, patchErr := env.DB.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "sender", Patch: map[string]jsontext.Value{notification.MetadataKey("reader"): raw}})
		require.NoError(t, patchErr)
		return out.Event
	}
	env.Broadcaster.InvalidateInbox()
	waitRead(2)
	for range 300 {
		env.Broadcaster.Broadcast(daemon.NewResetMsg(pid, 0))
	}
	patch("first")
	blocking.gates[0] <- struct{}{}
	require.Equal(t, "event: inbox.changed\ndata: {}\n", scanCostFrame(t, reader))
	waitRead(3)
	second := patch("second")
	env.Broadcaster.Broadcast(daemon.NewEventMsg(pid, second))
	blocking.gates[1] <- struct{}{}
	require.Equal(t, "event: inbox.changed\ndata: {}\n", scanCostFrame(t, reader))
}
