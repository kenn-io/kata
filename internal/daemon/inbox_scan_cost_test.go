package daemon_test

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"fmt"
	"maps"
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
	mu     sync.Mutex
	scans  map[string]int
	graphs int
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
func (s *inboxScanCounter) ReadCommentGraph(ctx context.Context, query db.CommentGraphQuery) (db.CommentGraphData, error) {
	s.mu.Lock()
	s.graphs++
	s.mu.Unlock()
	return s.Storage.ReadCommentGraph(ctx, query)
}
func (s *inboxScanCounter) graphCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.graphs
}
func (s *inboxScanCounter) counts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.scans)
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
			var watched db.Issue
			// Populate several recipients with typed replies and an oversized row,
			// so the baseline records the actual projection work per watcher.
			for _, project := range []db.Project{first, second} {
				for i := range 12 {
					title := fmt.Sprintf("request %d", i)
					if i == 0 {
						title = strings.Repeat("x", 70<<10)
					}
					row, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "sender"})
					require.NoError(t, err)
					if project.ID == first.ID && i == 0 {
						watched = row
					}
					comment, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: row.ID, Author: "sender", Body: "reply"})
					require.NoError(t, err)
					recipient := "third"
					if i%2 == 0 {
						if project.ID == first.ID {
							recipient = "reader"
						} else {
							recipient = "second"
						}
					}
					value := fmt.Sprintf(`{"from":"sender","message":"inspect","re":%q,"kind":"reply"}`, comment.UID)
					_, err = store.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: row.ID, Actor: "sender", Patch: map[string]jsontext.Value{notification.MetadataKey(recipient): jsontext.Value(value)}})
					require.NoError(t, err)
				}
			}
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
				require.Regexp(t, `^event: inbox.ready\ndata: {"snapshot":"v1:[0-9a-f]{64}"}\n$`, testenv.ReadSSEFrame(t, reader))
				return reader
			}
			baselineStart := time.Now()
			reader := connect("reader", first.ID)
			_ = connect("second", second.ID)
			_ = connect("third", 0)
			t.Logf("three baselines: %s, comment graph reads=%d", time.Since(baselineStart), counter.graphCount())
			require.Positive(t, counter.graphCount(), "typed replies must exercise comment projection")
			before := counter.counts()
			beforeGraphs := counter.graphCount()
			payload := fmt.Sprintf(`{"diff":{%q:{"from":null,"to":{"from":"sender","message":"other"}}}}`, notification.MetadataKey("other"))
			unrelated := daemon.NewEventMsg(first.ID, db.Event{ProjectID: first.ID, Type: "issue.metadata_updated", Payload: payload})
			for range 12 {
				broadcast.Broadcast(unrelated)
				<-time.After(5 * time.Millisecond) //nolint:kennlint // deadlinetest: pacing distinguishes sequential traffic from a burst
			}
			sequential := counter.counts()
			for range 100 {
				broadcast.Broadcast(unrelated)
			}
			<-time.After(50 * time.Millisecond) //nolint:kennlint // deadlinetest: give the deliberately separate burst time to drain
			burst := counter.counts()
			require.Equal(t, beforeGraphs, counter.graphCount(), "unrelated activity must not reread comment graphs")
			key := func(project int64, recipient string) string {
				return fmt.Sprintf("%d/%s", project, notification.MetadataKey(recipient))
			}
			for _, view := range []string{key(first.ID, "reader"), key(second.ID, "second"), key(0, "third")} {
				require.Positive(t, before[view], "each connected inbox must establish a baseline")
				t.Logf("%s sequential=%d burst=%d", view, sequential[view]-before[view], burst[view]-sequential[view])
				require.Equal(t, before[view], burst[view], "unrelated metadata must not rescan this inbox")
			}
			commentStart := time.Now()
			commentBefore := counter.counts()
			graphsBefore := counter.graphCount()
			for range 12 {
				_, event, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "sender", Body: "unrelated"})
				require.NoError(t, err)
				broadcast.Broadcast(daemon.NewEventMsg(first.ID, event))
				<-time.After(5 * time.Millisecond) //nolint:kennlint // deadlinetest: distinguish sequential activity from bursts
			}
			<-time.After(100 * time.Millisecond) //nolint:kennlint // deadlinetest: let subscribers finish the final recheck
			t.Logf("sequential comments: elapsed=%s scans before=%v after=%v graph reads=%d", time.Since(commentStart), commentBefore, counter.counts(), counter.graphCount()-graphsBefore)
			burstBefore, burstGraphs := counter.counts(), counter.graphCount()
			burstStart := time.Now()
			for range 30 {
				_, event, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "sender", Body: "burst"})
				require.NoError(t, err)
				broadcast.Broadcast(daemon.NewEventMsg(first.ID, event))
			}
			<-time.After(100 * time.Millisecond) //nolint:kennlint // deadlinetest: let subscribers finish the burst
			t.Logf("burst comments: elapsed=%s scans before=%v after=%v graph reads=%d", time.Since(burstStart), burstBefore, counter.counts(), counter.graphCount()-burstGraphs)
			require.Equal(t, commentBefore, counter.counts(), "unrelated comments must not rescan inboxes")
			titleBefore, titleGraphs := counter.counts(), counter.graphCount()
			for i := range 12 {
				title := fmt.Sprintf("unrelated title %d", i)
				_, event, changed, editErr := store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Title: &title, Actor: "sender"})
				require.NoError(t, editErr)
				require.True(t, changed)
				broadcast.Broadcast(daemon.NewEventMsg(first.ID, *event))
				<-time.After(5 * time.Millisecond) //nolint:kennlint // deadlinetest: distinguish sequential edits
			}
			<-time.After(100 * time.Millisecond) //nolint:kennlint // deadlinetest: let subscribers finish
			t.Logf("unrelated titles: scans before=%v after=%v graph reads=%d", titleBefore, counter.counts(), counter.graphCount()-titleGraphs)
			require.Equal(t, titleBefore, counter.counts(), "unrelated title edits must not rescan inboxes")
			require.Equal(t, titleGraphs, counter.graphCount())
			_, titleEvent, changed, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: watched.ID, Title: new("changed watched title"), Actor: "sender"})
			require.NoError(t, err)
			require.True(t, changed)
			broadcast.Broadcast(daemon.NewEventMsg(first.ID, *titleEvent))
			require.Regexp(t, `^event: inbox.changed\ndata: {"snapshot":"v1:[0-9a-f]{64}"}\n$`, testenv.ReadSSEFrame(t, reader))
			out, err := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "sender", Patch: map[string]jsontext.Value{notification.MetadataKey("reader"): jsontext.Value(`{"from":"sender","message":"visible"}`)}})
			require.NoError(t, err)
			require.True(t, out.Changed)
			broadcast.Broadcast(daemon.NewEventMsg(first.ID, out.Event))
			require.Regexp(t, `^event: inbox.changed\ndata: {"snapshot":"v1:[0-9a-f]{64}"}\n$`, testenv.ReadSSEFrame(t, reader))
		})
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
	if read == 3 {
		rows, err := s.Storage.ListAllIssues(ctx, p)
		s.reached <- read
		select {
		case <-s.gates[1]:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return rows, err
	}
	if read == 2 {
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
	require.Regexp(t, `^event: inbox.ready\ndata: {"snapshot":"v1:[0-9a-f]{64}"}\n$`, testenv.ReadSSEFrame(t, reader))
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
	require.Regexp(t, `^event: inbox.changed\ndata: {"snapshot":"v1:[0-9a-f]{64}"}\n$`, testenv.ReadSSEFrame(t, reader))
	waitRead(3)
	second := patch("second")
	env.Broadcaster.Broadcast(daemon.NewEventMsg(pid, second))
	currentResponse, err := env.HTTP.Do(request.Clone(ctx))
	require.NoError(t, err)
	t.Cleanup(func() { _ = currentResponse.Body.Close() })
	current := testenv.ReadSSEFrame(t, bufio.NewReader(currentResponse.Body))
	require.Regexp(t, `^event: inbox.ready\ndata: {"snapshot":"v1:[0-9a-f]{64}"}\n$`, current)
	blocking.gates[1] <- struct{}{}
	require.Equal(t, strings.Replace(current, "inbox.ready", "inbox.changed", 1), testenv.ReadSSEFrame(t, reader))
}

func inboxCollisionFixture(t *testing.T, store *sqlitestore.Store, message string) (db.Project, db.Issue) {
	t.Helper()
	project, err := store.CreateProject(t.Context(), "collision-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Request", Author: "sender"})
	require.NoError(t, err)
	other, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Other", Author: "sender"})
	require.NoError(t, err)
	reply, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "sender", Body: "Reply"})
	require.NoError(t, err)
	reply.UID = "01AAAAAAAAAAAAAAAAAAABCDEF"
	_, err = store.ExecContext(t.Context(), `UPDATE comments SET uid=? WHERE id=?`, reply.UID, reply.ID)
	require.NoError(t, err)
	_, err = store.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "sender", Patch: map[string]jsontext.Value{
		notification.MetadataKey("reader"): jsontext.Value(fmt.Sprintf(`{"from":"sender","message":%q,"kind":"reply","re":%q}`, message, reply.UID)),
	}})
	require.NoError(t, err)
	return project, other
}

func addInboxCollision(t *testing.T, store *sqlitestore.Store, other db.Issue) db.Event {
	t.Helper()
	collision, event, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: other.ID, Author: "sender", Body: "Collision"})
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), `UPDATE comments SET uid=? WHERE id=?`, "01BBBBBBBBBBBBBBBBBBABCDEF", collision.ID)
	require.NoError(t, err)
	event.Payload = `{"comment_uid":"01BBBBBBBBBBBBBBBBBBABCDEF"}`
	return event
}

func TestInboxReplyUsesCurrentCommentHandle(t *testing.T) {
	env := testenv.New(t)
	_, other := inboxCollisionFixture(t, env.DB, "latest: reply c:abcdef by sender")
	addInboxCollision(t, env.DB, other)
	status, body := env.Get(t, "/api/v1/inbox?for=reader")
	require.Equal(t, http.StatusOK, status, string(body))
	require.Contains(t, string(body), "latest: reply c:aabcdef by sender")
}

func TestInboxStreamCommentCollisionChangesHandle(t *testing.T) {
	env := testenv.New(t)
	project, other := inboxCollisionFixture(t, env.DB, "reply")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, env.URL+"/api/v1/events/stream?for=reader", nil)
	require.NoError(t, err)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := env.HTTP.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	reader := bufio.NewReader(resp.Body)
	require.Contains(t, testenv.ReadSSEFrame(t, reader), "event: inbox.ready")
	event := addInboxCollision(t, env.DB, other)
	env.Broadcaster.Broadcast(daemon.NewEventMsg(project.ID, event))
	require.Contains(t, testenv.ReadSSEFrame(t, reader), "event: inbox.changed")
	status, body := env.Get(t, "/api/v1/inbox?for=reader")
	require.Equal(t, http.StatusOK, status, string(body))
	require.Contains(t, string(body), "latest: reply c:aabcdef by sender")
}
