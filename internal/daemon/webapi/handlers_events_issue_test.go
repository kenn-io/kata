package webapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

type countingEventStore struct {
	db.Storage
	reads atomic.Int64
}

func (s *countingEventStore) EventsAfter(ctx context.Context, params db.EventsAfterParams) ([]db.Event, error) {
	s.reads.Add(1)
	return s.Storage.EventsAfter(ctx, params)
}

func TestUISnapshotCachesEffectiveCloseEvent(t *testing.T) {
	var store *countingEventStore
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity(), testenv.Option(func(cfg *httpd.Config) {
		cfg.UIStore = cfg.DB.(db.UIStore)
		store = &countingEventStore{Storage: cfg.DB}
		cfg.DB = store
	}))
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue := testfix.CreateIssue(t, env.DB, project.ID, "Closed task", nil)
	daemontest.NewScopedTokens(t, env, project, issue)
	_, closed, changed, err := env.DB.CloseIssueWithEvents(t.Context(), issue.ID, "done", "tester", "Finished", nil)
	require.NoError(t, err)
	require.True(t, changed)
	path := "/api/v1/ui/snapshot?view=all-open&include_history=true&selected_issue_uid=" + issue.UID
	first, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"Authorization": "Bearer bootstrap-token"})
	require.Equal(t, http.StatusOK, first.StatusCode, string(body))
	var snapshot struct {
		Selected struct {
			EffectiveCloseEvent *db.Event `json:"effective_close_event"`
		} `json:"selected"`
	}
	require.NoError(t, json.Unmarshal(body, &snapshot))
	require.NotNil(t, snapshot.Selected.EffectiveCloseEvent)
	require.Equal(t, closed[0].UID, snapshot.Selected.EffectiveCloseEvent.UID)
	require.NotEmpty(t, first.Header.Get("ETag"))
	reads := store.reads.Load()
	require.Positive(t, reads)

	second, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"Authorization": "Bearer bootstrap-token"})
	require.Equal(t, http.StatusOK, second.StatusCode, string(body))
	require.Equal(t, first.Header.Get("ETag"), second.Header.Get("ETag"))
	snapshot.Selected.EffectiveCloseEvent = nil
	require.NoError(t, json.Unmarshal(body, &snapshot))
	require.NotNil(t, snapshot.Selected.EffectiveCloseEvent)
	require.Equal(t, closed[0].UID, snapshot.Selected.EffectiveCloseEvent.UID)
	require.Equal(t, reads, store.reads.Load())

	_, _, err = env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "Follow-up"})
	require.NoError(t, err)
	third, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"If-None-Match": first.Header.Get("ETag"), "Authorization": "Bearer bootstrap-token"})
	require.Equal(t, http.StatusOK, third.StatusCode, string(body))
	require.NotEqual(t, first.Header.Get("ETag"), third.Header.Get("ETag"))
	snapshot.Selected.EffectiveCloseEvent = nil
	require.NoError(t, json.Unmarshal(body, &snapshot))
	require.NotNil(t, snapshot.Selected.EffectiveCloseEvent)
	require.Equal(t, closed[0].UID, snapshot.Selected.EffectiveCloseEvent.UID)
	require.Greater(t, store.reads.Load(), reads)
}

func TestUISnapshotProjectsEffectiveCloseEventAndRequiresHistory(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue := testfix.CreateIssue(t, env.DB, project.ID, "Closed task", nil)
	daemontest.NewScopedTokens(t, env, project, issue)
	_, closed, changed, err := env.DB.CloseIssueWithEvents(t.Context(), issue.ID, "done", "tester", "Finished", nil)
	require.NoError(t, err)
	require.True(t, changed)

	path := "/api/v1/ui/snapshot?view=all-open&include_history=true&selected_issue_uid=" + issue.UID
	scoped, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"Authorization": "Bearer worker-token"})
	require.Equal(t, http.StatusOK, scoped.StatusCode, string(body))
	var snapshot struct {
		Selected struct {
			EffectiveCloseEvent *db.Event `json:"effective_close_event"`
		} `json:"selected"`
	}
	require.NoError(t, json.Unmarshal(body, &snapshot))
	require.NotNil(t, snapshot.Selected.EffectiveCloseEvent)
	require.Equal(t, closed[0].UID, snapshot.Selected.EffectiveCloseEvent.UID)
	require.Empty(t, snapshot.Selected.EffectiveCloseEvent.OriginInstanceUID)

	withoutHistory := "/api/v1/ui/snapshot?view=all-open&selected_issue_uid=" + issue.UID
	scoped, body = daemontest.EnvDoRaw(t, env, http.MethodGet, withoutHistory, nil, map[string]string{"Authorization": "Bearer worker-token"})
	require.Equal(t, http.StatusOK, scoped.StatusCode, string(body))
	require.NotContains(t, string(body), `"effective_close_event"`)
}

type snapshotHookStore struct {
	db.UIStore
	afterRead func()
}

type delayedCursorStore struct {
	*snapshotHookStore
	delay    atomic.Bool
	observed chan struct{}
	release  chan struct{}
}

func (s *delayedCursorStore) UIEventCursor(ctx context.Context) (int64, error) {
	cursor, err := s.UIStore.UIEventCursor(ctx)
	if s.delay.CompareAndSwap(true, false) {
		close(s.observed)
		select {
		case <-s.release:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return cursor, err
}

func (s *snapshotHookStore) ReadUISnapshot(ctx context.Context, query db.UISnapshotQuery) (db.UISnapshotData, error) {
	data, err := s.UIStore.ReadUISnapshot(ctx, query)
	if err == nil && s.afterRead != nil {
		hook := s.afterRead
		s.afterRead = nil
		hook()
	}
	return data, err
}

func TestUISnapshotDoesNotReuseOmittedCloseAfterConcurrentCursorAdvance(t *testing.T) {
	var store *delayedCursorStore
	env := testenv.New(t, testenv.Option(func(cfg *httpd.Config) {
		store = &delayedCursorStore{
			snapshotHookStore: &snapshotHookStore{UIStore: cfg.DB.(db.UIStore)},
			observed:          make(chan struct{}), release: make(chan struct{}),
		}
		cfg.UIStore = store
	}))
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue := testfix.CreateIssue(t, env.DB, project.ID, "Concurrent close", nil)
	_, closed, changed, err := env.DB.CloseIssueWithEvents(t.Context(), issue.ID, "done", "tester", "Completed", nil)
	require.NoError(t, err)
	require.True(t, changed)
	store.afterRead = func() {
		daemontest.InsertRemoteIssueHistoryEvent(t, env, project, issue, "00000000000000000000000001", "7ZZZZZZZZZZZZZZZZZZZZZZZZZ", "issue.closed",
			closed[0].HLCPhysicalMS+1, 0, `{"reason":"done"}`, closed[0].CreatedAt)
	}
	path := "/api/v1/ui/snapshot?view=all-open&include_history=true&selected_issue_uid=" + issue.UID
	store.delay.Store(true)
	released := false
	defer func() {
		if !released {
			close(store.release)
		}
	}()
	type response struct {
		status int
		body   []byte
	}
	result := make(chan response, 1)
	go func() {
		resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"If-None-Match": `"old"`})
		result <- response{resp.StatusCode, body}
	}()
	select {
	case <-store.observed:
	case <-time.After(5 * time.Second):
		t.Fatal("cursor read did not start")
	}
	resp, body := daemontest.EnvGetRaw(t, env, path)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var snapshot struct {
		Selected struct {
			Issue db.UIIssue `json:"issue"`
		} `json:"selected"`
	}
	require.NoError(t, json.Unmarshal(body, &snapshot))
	require.Equal(t, issue.UID, snapshot.Selected.Issue.UID)
	require.NotContains(t, string(body), `"effective_close_event"`)
	close(store.release)
	released = true
	select {
	case got := <-result:
		require.Equal(t, http.StatusOK, got.status, string(got.body))
		require.NoError(t, json.Unmarshal(got.body, &snapshot))
		require.Equal(t, issue.UID, snapshot.Selected.Issue.UID)
		require.Contains(t, string(got.body), `"effective_close_event"`)
	case <-time.After(5 * time.Second):
		t.Fatal("delayed request did not finish")
	}
}

func TestUISnapshotFormerTranscriptURL(t *testing.T) {
	svc, err := agentsview.NewService(config.ResolvedAgentsView{BrowserURL: "https://new.example", FormerURLs: []string{"https://old.example/base"}}, false)
	require.NoError(t, err)
	env := testenv.New(t, testenv.Option(func(cfg *httpd.Config) { cfg.AgentsView = svc }))
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue := testfix.CreateIssue(t, env.DB, project.ID, "Closed task", nil)
	_, closed, _, err := env.DB.CloseIssueWithEvents(t.Context(), issue.ID, "done", "tester", "Completed", nil)
	require.NoError(t, err)
	payload := `{"transcript":{"agent":"pi","session_id":"session-1","url":"https://old.example/base/sessions/pi/session-1"}}`
	daemontest.InsertRemoteIssueHistoryEvent(t, env, project, issue, "00000000000000000000000001", "7ZZZZZZZZZZZZZZZZZZZZZZZZZ", "issue.closed", closed[0].HLCPhysicalMS+1, 0, payload, closed[0].CreatedAt)
	path := "/api/v1/ui/snapshot?view=all-open&include_history=true&selected_issue_uid=" + issue.UID
	var etag string
	for range 2 {
		resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		require.Contains(t, string(body), "https://new.example/sessions/pi/session-1")
		var snapshot api.UISnapshotResponseBody
		require.NoError(t, json.Unmarshal(body, &snapshot))
		require.NotNil(t, snapshot.Selected)
		require.NotNil(t, snapshot.Selected.EffectiveCloseEvent)
		var found bool
		for _, event := range snapshot.Selected.History {
			if event.UID == "00000000000000000000000001" {
				require.Equal(t, snapshot.Selected.EffectiveCloseEvent.Payload, event.Payload)
				require.Equal(t, snapshot.Selected.EffectiveCloseEvent.ContentHash, event.ContentHash)
				require.Equal(t, payload, event.Payload)
				require.Equal(t, "https://new.example/sessions/pi/session-1", event.TranscriptURL)
				found = true
			}
		}
		require.True(t, found)
		etag = resp.Header.Get("ETag")
	}
	unchanged, _ := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"If-None-Match": etag})
	require.Equal(t, http.StatusNotModified, unchanged.StatusCode)
	// A restarted daemon with changed link targets must reject the old validator.
	changed, err := agentsview.NewService(config.ResolvedAgentsView{BrowserURL: "https://next.example", FormerURLs: []string{"https://old.example/base"}}, false)
	require.NoError(t, err)
	server := testenv.NewServer(httpd.Config{DB: env.DB, AgentsView: changed})
	t.Cleanup(func() { _ = server.Close() })
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	resp, body := daemontest.EnvDoRaw(t, &testenv.Env{URL: ts.URL, HTTP: ts.Client()}, http.MethodGet, path, nil, map[string]string{"If-None-Match": etag})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Contains(t, string(body), "https://next.example/sessions/pi/session-1")
	require.NotEqual(t, etag, resp.Header.Get("ETag"))
	events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
	require.NoError(t, err)
	var found bool
	for _, event := range events {
		if event.UID == "00000000000000000000000001" {
			require.JSONEq(t, payload, event.Payload)
			found = true
		}
	}
	require.True(t, found)
}
