package daemon_test

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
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
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity(), testenv.Option(func(cfg *daemon.ServerConfig) {
		cfg.UIStore = cfg.DB.(db.UIStore)
		store = &countingEventStore{Storage: cfg.DB}
		cfg.DB = store
	}))
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue := createScopedHTTPTestIssue(t, env, project.ID, "Closed task", nil)
	newScopedTokens(t, env, project, issue)
	_, closed, changed, err := env.DB.CloseIssueWithEvents(t.Context(), issue.ID, "done", "tester", "Finished", nil)
	require.NoError(t, err)
	require.True(t, changed)
	path := "/api/v1/ui/snapshot?view=all-open&include_history=true&selected_issue_uid=" + issue.UID
	first, body := envDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"Authorization": "Bearer bootstrap-token"})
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

	second, body := envDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"Authorization": "Bearer bootstrap-token"})
	require.Equal(t, http.StatusOK, second.StatusCode, string(body))
	require.Equal(t, first.Header.Get("ETag"), second.Header.Get("ETag"))
	snapshot.Selected.EffectiveCloseEvent = nil
	require.NoError(t, json.Unmarshal(body, &snapshot))
	require.NotNil(t, snapshot.Selected.EffectiveCloseEvent)
	require.Equal(t, closed[0].UID, snapshot.Selected.EffectiveCloseEvent.UID)
	require.Equal(t, reads, store.reads.Load())

	_, _, err = env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "Follow-up"})
	require.NoError(t, err)
	third, body := envDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"If-None-Match": first.Header.Get("ETag"), "Authorization": "Bearer bootstrap-token"})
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
	issue := createScopedHTTPTestIssue(t, env, project.ID, "Closed task", nil)
	newScopedTokens(t, env, project, issue)
	_, closed, changed, err := env.DB.CloseIssueWithEvents(t.Context(), issue.ID, "done", "tester", "Finished", nil)
	require.NoError(t, err)
	require.True(t, changed)

	path := "/api/v1/ui/snapshot?view=all-open&include_history=true&selected_issue_uid=" + issue.UID
	scoped, body := envDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"Authorization": "Bearer worker-token"})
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
	scoped, body = envDoRaw(t, env, http.MethodGet, withoutHistory, nil, map[string]string{"Authorization": "Bearer worker-token"})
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
	env := testenv.New(t, testenv.Option(func(cfg *daemon.ServerConfig) {
		store = &delayedCursorStore{
			snapshotHookStore: &snapshotHookStore{UIStore: cfg.DB.(db.UIStore)},
			observed:          make(chan struct{}), release: make(chan struct{}),
		}
		cfg.UIStore = store
	}))
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue := createScopedHTTPTestIssue(t, env, project.ID, "Concurrent close", nil)
	_, closed, changed, err := env.DB.CloseIssueWithEvents(t.Context(), issue.ID, "done", "tester", "Completed", nil)
	require.NoError(t, err)
	require.True(t, changed)
	store.afterRead = func() {
		insertRemoteIssueHistoryEvent(t, env, project, issue, "00000000000000000000000001", "7ZZZZZZZZZZZZZZZZZZZZZZZZZ", "issue.closed",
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
		resp, body := envDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"If-None-Match": `"old"`})
		result <- response{resp.StatusCode, body}
	}()
	select {
	case <-store.observed:
	case <-time.After(5 * time.Second):
		t.Fatal("cursor read did not start")
	}
	resp, body := envGetRaw(t, env, path)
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

// The issue history contract filters before limit and acknowledges the resolved
// subject even on the final empty page, so clients can reject older daemons.
func TestPollProjectEventsIssuePagination(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	mkIssue(t, env, project.ID, "Unrelated before")
	issue, created := mkIssueWithEvent(t, env, project.ID, "Subject")
	mkIssue(t, env, project.ID, "Unrelated between")
	_, commented, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "Progress"})
	require.NoError(t, err)
	for _, ref := range []string{issue.ShortID, issue.UID, project.Name + "#" + issue.ShortID} {
		after := int64(0)
		for _, want := range []int64{created.ID, commented.ID, 0} {
			resp, body := envGetRaw(t, env, fmt.Sprintf("%s?issue=%s&after_id=%d&limit=1", scopedProjectPath(project.ID, "events"), url.QueryEscape(ref), after))
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			require.Equal(t, issue.UID, resp.Header.Get("X-Kata-Events-Issue-UID"))
			var page api.PollEventsBody
			require.NoError(t, json.Unmarshal(body, &page))
			require.False(t, page.ResetRequired)
			if want == 0 {
				require.Empty(t, page.Events)
				require.Equal(t, after, page.NextAfterID)
				continue
			}
			require.Len(t, page.Events, 1)
			require.Equal(t, want, page.Events[0].EventID)
			require.Equal(t, issue.UID, *page.Events[0].IssueUID)
			require.Equal(t, want, page.NextAfterID)
			after = page.NextAfterID
		}
	}
	other, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	foreign := mkIssue(t, env, other.ID, "Foreign")
	for _, ref := range []string{"invalid!", foreign.UID, other.Name + "#" + foreign.ShortID} {
		resp, body := envGetRaw(t, env, scopedProjectPath(project.ID, "events")+"?issue="+url.QueryEscape(ref))
		require.Equal(t, http.StatusNotFound, resp.StatusCode, string(body))
	}
	for _, suffix := range []string{"&limit=0", "&after_id=-1"} {
		resp, _ := envGetRaw(t, env, scopedProjectPath(project.ID, "events")+"?issue="+issue.UID+suffix)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	}
	_, err = env.DB.PurgeIssue(t.Context(), foreign.ID, "tester", nil)
	require.NoError(t, err)
	// Purging another issue in this project leaves the subject's history
	// readable, both fresh and from a cursor held across the purge.
	doomed := mkIssue(t, env, project.ID, "Doomed")
	_, err = env.DB.PurgeIssue(t.Context(), doomed.ID, "tester", nil)
	require.NoError(t, err)
	for after, want := range map[int64][]int64{0: {created.ID, commented.ID}, created.ID: {commented.ID}} {
		resp, body := envGetRaw(t, env, fmt.Sprintf("%s?issue=%s&after_id=%d", scopedProjectPath(project.ID, "events"), issue.UID, after))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var page api.PollEventsBody
		require.NoError(t, json.Unmarshal(body, &page))
		require.False(t, page.ResetRequired)
		got := make([]int64, 0, len(page.Events))
		for _, event := range page.Events {
			got = append(got, event.EventID)
		}
		require.Equal(t, want, got)
	}
}

func TestPollProjectEventsIssueScopedHistory(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := createScopedHTTPTestIssue(t, env, project.ID, "Root", nil)
	hidden := createScopedHTTPTestIssue(t, env, project.ID, "Hidden", nil)
	other := createScopedHTTPTestIssue(t, env, project.ID, "Other hidden peer", nil)
	newScopedTokens(t, env, project, root)
	headers := map[string]string{"Authorization": "Bearer worker-token"}
	resp, body := envDoRaw(t, env, http.MethodGet, scopedProjectPath(project.ID, "events")+"?issue="+hidden.UID, nil, headers)
	require.Equal(t, http.StatusNotFound, resp.StatusCode, string(body))
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	// Each hidden-peer link is omitted from history. A visible comment after
	// multiple omitted pages must still fill this limit=1 response.
	for range 2 {
		peer := createScopedHTTPTestIssue(t, env, project.ID, "Hidden peer", nil)
		resp, body = envDoRaw(t, env, http.MethodPost, scopedProjectPath(project.ID, "issues/"+root.ShortID+"/links"),
			map[string]any{"actor": "coordinator", "type": "blocks", "to_ref": peer.UID}, map[string]string{"Authorization": "Bearer coordinator-token"})
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	}
	_, comment, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: root.ID, Author: "tester", Body: "Visible progress"})
	require.NoError(t, err)
	resp, body = envDoRaw(t, env, http.MethodGet, fmt.Sprintf("%s?issue=%s&after_id=%d&limit=1", scopedProjectPath(project.ID, "events"), root.UID, after), nil, headers)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Equal(t, root.UID, resp.Header.Get("X-Kata-Events-Issue-UID"))
	var page api.PollEventsBody
	require.NoError(t, json.Unmarshal(body, &page))
	require.False(t, page.ResetRequired)
	require.Len(t, page.Events, 1)
	require.Equal(t, comment.ID, page.Events[0].EventID)
	require.Empty(t, page.Events[0].OriginInstanceUID)
	require.Empty(t, page.Events[0].ContentHash)
	// Compound link history survives with its peer-bearing payload redacted.
	resp, body = envDoRaw(t, env, http.MethodPatch, scopedProjectPath(project.ID, "issues/"+root.ShortID),
		map[string]any{"actor": "coordinator", "links_delta": map[string]any{"add_related": []string{hidden.UID, other.UID}}},
		map[string]string{"Authorization": "Bearer coordinator-token"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Contains(t, string(body), "issue.links_changed")
	resp, body = envDoRaw(t, env, http.MethodGet, fmt.Sprintf("%s?issue=%s&after_id=%d&limit=1", scopedProjectPath(project.ID, "events"), root.UID, comment.ID), nil, headers)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	page = api.PollEventsBody{}
	require.NoError(t, json.Unmarshal(body, &page))
	require.False(t, page.ResetRequired)
	require.Len(t, page.Events, 1, string(body))
	require.Equal(t, "issue.links_changed", page.Events[0].Type)
	require.Empty(t, page.Events[0].Payload)
	require.NotContains(t, string(body), hidden.UID)
}

// A close pulled from a hub is stored with its issue UID in the header and no
// local issue row. Issue history must still return it and select it.
func TestPollProjectEventsIssuePulledClose(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store, "pulled")
		issue := f.visible
		expiresAt := time.Now().UTC().Add(time.Hour)
		_, _, err := store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
			PlaintextToken: "history-token-pulled", Actor: "member", AdminActor: db.BootstrapActor,
			Scope: &db.APITokenScope{
				Kind: db.APITokenScopeIssueSubtree, ProjectUID: f.public.UID, RootIssueUID: issue.UID,
			}, ExpiresAt: &expiresAt,
		})
		require.NoError(t, err)
		_, closed, changed, err := store.CloseIssueWithEvents(t.Context(), issue.ID, "done", "member", "Closed before newer federated evidence.", nil)
		require.NoError(t, err)
		require.True(t, changed)
		require.Len(t, closed, 1)
		remote := db.RemoteEvent{
			EventUID: fmt.Sprintf("%026d", 1), OriginInstanceUID: "7ZZZZZZZZZZZZZZZZZZZZZZZZZ",
			ProjectUID: f.public.UID, ProjectName: f.public.Name, IssueUID: &issue.UID,
			Type: "issue.closed", Actor: "member", HLCPhysicalMS: closed[0].HLCPhysicalMS + 1,
			Payload:   jsontext.Value(`{"reason":"done","transcript":{"agent":"pi","session_id":"pulled-1"},"evidence":[{"type":"commit","sha":"0123456789abcdef0123456789abcdef01234567"}]}`),
			CreatedAt: closed[0].CreatedAt,
		}
		remote.ContentHash, err = db.RemoteEventContentHash(remote)
		require.NoError(t, err)
		inserted, err := store.InsertRemoteEvent(t.Context(), f.public.ID, remote)
		require.NoError(t, err)
		require.True(t, inserted)

		path := fmt.Sprintf("%s?issue=%s&include_effective_close_event_uid=true", scopedProjectPath(f.public.ID, "events"), issue.UID)
		for _, token := range []string{"member-pulled-test-token", "history-token-pulled"} {
			status, _, body := f.request(t, http.MethodGet, path, "", nil, map[string]string{"Authorization": "Bearer " + token})
			require.Equal(t, http.StatusOK, status, string(body))
			var page api.PollEventsBody
			require.NoError(t, json.Unmarshal(body, &page))
			require.Equal(t, remote.EventUID, page.EffectiveCloseEventUID, string(body))
			var selected *api.EventEnvelope
			for i := range page.Events {
				if page.Events[i].EventUID == remote.EventUID {
					selected = &page.Events[i]
				}
			}
			require.NotNil(t, selected, "the selected close must be returned in issue history")
			require.NotNil(t, selected.IssueUID)
			require.Equal(t, issue.UID, *selected.IssueUID)
			require.Contains(t, string(selected.Payload), "0123456789abcdef0123456789abcdef01234567")

			for _, query := range []string{"session=pulled-1", "issue=" + issue.UID + "&session=pulled-1"} {
				auditPath := fmt.Sprintf("/api/v1/audit/closes?project_id=%d&%s", f.public.ID, query)
				status, _, body := f.request(t, http.MethodGet, auditPath, "", nil, map[string]string{"Authorization": "Bearer " + token})
				require.Equal(t, http.StatusOK, status, string(body))
				var audit api.AuditClosesResponse
				require.NoError(t, json.Unmarshal(body, &audit.Body))
				require.Len(t, audit.Body.Rows, 1, "%s: %s", token, body)
				row := audit.Body.Rows[0]
				require.Equal(t, issue.ShortID, row.Issue)
				require.NotNil(t, row.Transcript)
				require.Equal(t, "pulled-1", row.Transcript.SessionID)
				require.Equal(t, []string{"commit"}, row.EvidenceTypes)
			}
		}
	})
}

func TestPollProjectEventsIssueReturnsEffectiveCloseEvent(t *testing.T) {
	t.Run("federated tie keeps origin identity private", func(t *testing.T) {
		env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
		project, err := env.DB.CreateProject(t.Context(), "example-project")
		require.NoError(t, err)
		issue := createScopedHTTPTestIssue(t, env, project.ID, "Close evidence", nil)
		newScopedTokens(t, env, project, issue)
		_, closedEvents, changed, err := env.DB.CloseIssueWithEvents(t.Context(), issue.ID, "done", "tester", "Completed with a source close event.", nil)
		require.NoError(t, err)
		require.True(t, changed)
		require.Len(t, closedEvents, 1)

		remoteUID := "00000000000000000000000001"
		remoteOrigin := "7ZZZZZZZZZZZZZZZZZZZZZZZZZ"
		insertRemoteIssueHistoryEvent(t, env, project, issue, remoteUID, remoteOrigin, "issue.closed",
			closedEvents[0].HLCPhysicalMS, closedEvents[0].HLCCounter,
			`{"reason":"done","evidence":[{"type":"commit","sha":"0123456789abcdef0123456789abcdef01234567"}]}`,
			closedEvents[0].CreatedAt)

		path := fmt.Sprintf("%s?issue=%s&include_effective_close_event_uid=true", scopedProjectPath(project.ID, "events"), url.QueryEscape(issue.UID))
		resp, body := envDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"Authorization": "Bearer worker-token"})
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		require.Equal(t, issue.UID, resp.Header.Get("X-Kata-Events-Issue-UID"))
		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &raw))
		var effectiveUID string
		require.NoError(t, json.Unmarshal(raw["effective_close_event_uid"], &effectiveUID), string(body))
		require.Equal(t, remoteUID, effectiveUID, string(body))
		var page api.PollEventsBody
		require.NoError(t, json.Unmarshal(body, &page))
		require.NotEmpty(t, page.Events)
		foundEffectiveClose := false
		for _, event := range page.Events {
			require.Empty(t, event.OriginInstanceUID, "scoped history keeps origin identity redacted")
			foundEffectiveClose = foundEffectiveClose || event.EventUID == remoteUID
		}
		require.True(t, foundEffectiveClose, "the selected close must remain available in scoped history")
		require.NotContains(t, string(body), remoteOrigin)
	})

	t.Run("provider transitions clear prior evidence", func(t *testing.T) {
		env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
		project, err := env.DB.CreateProject(t.Context(), "example-project")
		require.NoError(t, err)
		issue := createScopedHTTPTestIssue(t, env, project.ID, "Provider status", nil)
		newScopedTokens(t, env, project, issue)
		_, closedEvents, changed, err := env.DB.CloseIssueWithEvents(t.Context(), issue.ID, "done", "tester", "Completed with evidence.", nil)
		require.NoError(t, err)
		require.True(t, changed)
		require.Len(t, closedEvents, 1)
		baseHLC := closedEvents[0].HLCPhysicalMS
		origin := "7ZZZZZZZZZZZZZZZZZZZZZZZZZ"
		createdAt := closedEvents[0].CreatedAt
		insertRemoteIssueHistoryEvent(t, env, project, issue, "00000000000000000000000002", origin, "issue.updated",
			baseHLC+1, 0, `{"status":"open"}`, createdAt)
		insertRemoteIssueHistoryEvent(t, env, project, issue, "00000000000000000000000003", origin, "issue.snapshot",
			baseHLC+2, 0, `{"uid":"`+issue.UID+`","short_id":"`+issue.ShortID+`","title":"Provider status","body":"","author":"`+issue.Author+`","status":"closed","metadata":{},"created_at":"`+issue.CreatedAt.UTC().Format(db.EventTimestampFormat)+`"}`, createdAt)

		path := fmt.Sprintf("%s?issue=%s&include_effective_close_event_uid=true", scopedProjectPath(project.ID, "events"), url.QueryEscape(issue.UID))
		resp, body := envDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"Authorization": "Bearer worker-token"})
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &raw))
		_, hasEffectiveClose := raw["effective_close_event_uid"]
		require.False(t, hasEffectiveClose, string(body))
		require.NotContains(t, string(body), `"status":"open"`)
	})

	t.Run("hidden project transitions cannot leave an older visible close selected", func(t *testing.T) {
		env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
		visible, err := env.DB.CreateProject(t.Context(), "example-project")
		require.NoError(t, err)
		hidden, err := env.DB.CreateProject(t.Context(), "restricted-project")
		require.NoError(t, err)
		hiddenTeam, _, err := env.DB.CreateTeam(t.Context(), "history-restricted-team", db.BootstrapActor)
		require.NoError(t, err)
		_, _, err = env.DB.SetProjectAccessPolicy(t.Context(), db.ProjectAccessPolicy{
			ProjectUID: hidden.UID, Visibility: "teams", TeamUIDs: []string{hiddenTeam.UID},
		}, db.BootstrapActor)
		require.NoError(t, err)
		issue := createScopedHTTPTestIssue(t, env, visible.ID, "Moved close evidence", nil)
		newScopedTokens(t, env, visible, issue)
		_, closedEvents, changed, err := env.DB.CloseIssueWithEvents(t.Context(), issue.ID, "done", "tester", "Closed before moving.", nil)
		require.NoError(t, err)
		require.True(t, changed)
		require.Len(t, closedEvents, 1)

		current, err := env.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		_, err = env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
			IssueID: current.ID, FromProjectID: visible.ID, ToProjectID: hidden.ID,
			IfMatchRev: current.Revision, Actor: "tester", Single: true,
		})
		require.NoError(t, err)

		origin := "7ZZZZZZZZZZZZZZZZZZZZZZZZZ"
		createdAt := closedEvents[0].CreatedAt
		insertRemoteIssueHistoryEvent(t, env, hidden, issue, "00000000000000000000000004", origin, "issue.updated",
			closedEvents[0].HLCPhysicalMS+100, 0, `{"status":"open"}`, createdAt)
		const hiddenCloseUID = "00000000000000000000000005"
		insertRemoteIssueHistoryEvent(t, env, hidden, issue, hiddenCloseUID, origin, "issue.closed",
			closedEvents[0].HLCPhysicalMS+200, 0,
			`{"reason":"done","evidence":[{"type":"commit","sha":"0123456789abcdef0123456789abcdef01234567"}]}`,
			createdAt)

		current, err = env.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		_, err = env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
			IssueID: current.ID, FromProjectID: hidden.ID, ToProjectID: visible.ID,
			IfMatchRev: current.Revision, Actor: "tester", Single: true,
		})
		require.NoError(t, err)

		path := fmt.Sprintf("%s?issue=%s&include_effective_close_event_uid=true", scopedProjectPath(visible.ID, "events"), url.QueryEscape(issue.UID))
		resp, body := envDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"Authorization": "Bearer worker-token"})
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &raw))
		_, hasEffectiveClose := raw["effective_close_event_uid"]
		require.False(t, hasEffectiveClose, string(body))
		require.NotContains(t, string(body), hiddenCloseUID)
	})
}

func TestUISnapshotReturnsCloseBeyondHistoryLimit(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		_, closed, changed, err := store.CloseIssueWithEvents(t.Context(), f.visible.ID, "done", "member", "Finished", nil)
		require.NoError(t, err)
		require.True(t, changed)
		for range 501 {
			_, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: f.visible.ID, Author: "member", Body: "follow-up"})
			require.NoError(t, err)
		}
		path := "/api/v1/ui/snapshot?view=all-open&include_history=true&selected_issue_uid=" + f.visible.UID
		status, _, body := f.request(t, http.MethodGet, path, "nonmember", nil, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		var snapshot struct {
			Selected struct {
				EffectiveCloseEvent *db.Event  `json:"effective_close_event"`
				History             []db.Event `json:"history"`
			} `json:"selected"`
		}
		require.NoError(t, json.Unmarshal(body, &snapshot))
		require.Len(t, snapshot.Selected.History, 500)
		require.NotNil(t, snapshot.Selected.EffectiveCloseEvent)
		require.Equal(t, closed[0].UID, snapshot.Selected.EffectiveCloseEvent.UID)
		for _, event := range snapshot.Selected.History {
			require.NotEqual(t, closed[0].UID, event.UID)
		}
	})
}

func TestPollProjectEventsIssueHidesEffectiveCloseWithPrivateReference(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		for referenceForm := range 2 {
			for evidenceForm := range 2 {
				t.Run(fmt.Sprintf("reference-%d/evidence-%d", referenceForm, evidenceForm), func(t *testing.T) {
					visible, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
						ProjectID: f.public.ID, Title: "Visible close evidence source", Author: "member",
					})
					require.NoError(t, err)

					evidenceType, reason := "duplicate-of", "duplicate"
					if evidenceForm == 1 {
						evidenceType, reason = "superseded-by", "superseded"
					}
					issueRef := f.issue.UID
					if referenceForm == 1 {
						issueRef = f.private.Name + "#" + f.issue.ShortID
					}
					_, closeEvents, changed, err := store.CloseIssueWithEvents(t.Context(), visible.ID, reason, "member",
						"Closed with a reference to a restricted issue.", []db.Evidence{{
							Type: evidenceType, IssueRef: issueRef,
						}})
					require.NoError(t, err)
					require.True(t, changed)
					require.Len(t, closeEvents, 1)

					path := fmt.Sprintf("%s?issue=%s&include_effective_close_event_uid=true", scopedProjectPath(f.public.ID, "events"), url.QueryEscape(visible.UID))
					status, _, body := f.request(t, http.MethodGet, path, "nonmember", nil, nil)
					require.Equal(t, http.StatusOK, status, string(body))
					var page api.PollEventsBody
					require.NoError(t, json.Unmarshal(body, &page))
					require.Empty(t, page.EffectiveCloseEventUID, string(body))
					for _, event := range page.Events {
						require.NotEqual(t, "issue.closed", event.Type, "a close with a hidden evidence target must remain omitted")
					}
				})
			}
		}
	})
}

func TestPollProjectEventsIssueOmitsCloseWhenEvidenceReferenceMovesBetweenAuthorizedProjects(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		target, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: f.public.ID, Title: "Evidence target", Author: "member",
		})
		require.NoError(t, err)
		_, closeEvents, changed, err := store.CloseIssueWithEvents(t.Context(), f.visible.ID, "duplicate", "member",
			"Closed with a historical short reference to its duplicate.", []db.Evidence{{
				Type: "duplicate-of", IssueRef: target.ShortID,
			}})
		require.NoError(t, err)
		require.True(t, changed)
		require.Len(t, closeEvents, 1)

		_, err = store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
			IssueID: target.ID, FromProjectID: f.public.ID, ToProjectID: f.private.ID,
			IfMatchRev: target.Revision, Actor: "member", Single: true,
		})
		require.NoError(t, err)

		path := fmt.Sprintf("%s?issue=%s&include_effective_close_event_uid=true",
			scopedProjectPath(f.public.ID, "events"), url.QueryEscape(f.visible.UID))
		status, _, body := f.request(t, http.MethodGet, path, "member", nil, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		var page api.PollEventsBody
		require.NoError(t, json.Unmarshal(body, &page))
		require.Empty(t, page.EffectiveCloseEventUID, string(body))
		for _, event := range page.Events {
			require.NotEqual(t, "issue.closed", event.Type,
				"a close replaced by a reference reset must not be advertised as the effective close")
		}
	})
}

func TestPollProjectEventsIssueSurvivesUnrelatedPolicyChangeWithHiddenEndpoint(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		_, _, err := store.CreateLinkAndEvent(t.Context(), db.CreateLinkParams{
			FromIssueID: f.visible.ID, ToIssueID: f.issue.ID, Type: "blocks", Author: "member",
		}, db.LinkEventParams{
			EventType: "issue.linked", EventIssueID: f.visible.ID,
			FromShortID: f.visible.ShortID, FromUID: f.visible.UID,
			ToShortID: f.issue.ShortID, ToUID: f.issue.UID, Actor: "member",
		})
		require.NoError(t, err)
		_, closed, _, err := store.CloseIssueWithEvents(t.Context(), f.visible.ID, "done", "member",
			"Completed the visible task.", []db.Evidence{{Type: "commit", SHA: "0123456789abcdef0123456789abcdef01234567"}})
		require.NoError(t, err)
		require.Len(t, closed, 1)

		f = projectAccessFixtureWithStorage(t, f, projectAccessReleaseStore{
			Storage: store,
			afterEventsAfter: func([]db.Event) {
				_, err := store.SetTeamMembership(t.Context(), f.team.UID, "unrelated-actor", true, "admin")
				require.NoError(t, err)
			},
		})
		path := fmt.Sprintf("%s?issue=%s&include_effective_close_event_uid=true",
			scopedProjectPath(f.public.ID, "events"), url.QueryEscape(f.visible.UID))
		status, _, body := f.request(t, http.MethodGet, path, "nonmember", nil, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		var page api.PollEventsBody
		require.NoError(t, json.Unmarshal(body, &page))
		require.Equal(t, closed[0].UID, page.EffectiveCloseEventUID)
	})
}

func insertRemoteIssueHistoryEvent(
	t *testing.T,
	env *testenv.Env,
	project db.Project,
	issue db.Issue,
	eventUID, originUID, eventType string,
	hlcPhysicalMS, hlcCounter int64,
	payload string,
	createdAt time.Time,
) {
	t.Helper()
	issueUID := issue.UID
	event := db.RemoteEvent{
		EventUID: eventUID, OriginInstanceUID: originUID,
		ProjectUID: project.UID, ProjectName: project.Name, IssueUID: &issueUID,
		Type: eventType, Actor: "tester", HLCPhysicalMS: hlcPhysicalMS, HLCCounter: hlcCounter,
		Payload: jsontext.Value(payload), CreatedAt: createdAt,
	}
	hash, err := db.RemoteEventContentHash(event)
	require.NoError(t, err)
	event.ContentHash = hash
	inserted, err := env.DB.InsertRemoteEvent(t.Context(), project.ID, event)
	require.NoError(t, err)
	require.True(t, inserted)
}

func TestPollProjectEventsIssueOmitsPrivatePeerEvents(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		_, err := store.CreateLink(t.Context(), db.CreateLinkParams{
			FromIssueID: f.visible.ID, ToIssueID: f.issue.ID, Type: "parent", Author: "member",
		})
		require.NoError(t, err)
		after, err := store.MaxEventID(t.Context())
		require.NoError(t, err)
		_, events, _, err := store.CloseIssueWithEvents(t.Context(), f.visible.ID, "done", "member", "Completed visible task", nil)
		require.NoError(t, err)
		require.Len(t, events, 1)
		_, comment, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: f.visible.ID, Author: "member", Body: "Visible follow-up"})
		require.NoError(t, err)
		// History omits the event that names a private peer instead of
		// truncating the read at it.
		status, headers, body := f.request(t, http.MethodGet, fmt.Sprintf("%s?issue=%s&after_id=%d", scopedProjectPath(f.public.ID, "events"), f.visible.UID, after), "nonmember", nil, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		require.Equal(t, f.visible.UID, headers.Get("X-Kata-Events-Issue-UID"))
		var page api.PollEventsBody
		require.NoError(t, json.Unmarshal(body, &page))
		require.False(t, page.ResetRequired)
		require.Len(t, page.Events, 1, string(body))
		require.Equal(t, comment.ID, page.Events[0].EventID)
		require.Equal(t, comment.ID, page.NextAfterID)
		require.NotContains(t, string(body), f.issue.UID)
	})
}

func TestPollProjectEventsMovedIssueRespectsHistoricalProjectAccess(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		_, err := store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: f.issue.ID, FromProjectID: f.private.ID, ToProjectID: f.public.ID, IfMatchRev: f.issue.Revision, Actor: "member"})
		require.NoError(t, err)
		path := fmt.Sprintf("%s?issue=%s", scopedProjectPath(f.public.ID, "events"), f.issue.UID)
		for _, tc := range []struct {
			actor       string
			wantCreated bool
		}{{"member", true}, {"nonmember", false}} {
			status, _, body := f.request(t, http.MethodGet, path, tc.actor, nil, nil)
			require.Equal(t, http.StatusOK, status, string(body))
			var page api.PollEventsBody
			require.NoError(t, json.Unmarshal(body, &page))
			found := false
			for _, event := range page.Events {
				if event.Type == "issue.created" {
					found = true
				}
			}
			require.Equal(t, tc.wantCreated, found, string(body))
		}
	})
}

func anonymousDeletedHistoryFixture(t *testing.T) (*testenv.Env, db.Project, db.Issue) {
	t.Helper()
	env := testenv.New(t, testenv.WithInsecureReadonly())
	project, issue, _ := setupClaimGateProject(t, env, false)
	_, _, _, err := env.DB.SoftDeleteIssue(t.Context(), issue.ID, "tester", "")
	require.NoError(t, err)
	return env, project, issue
}

func TestAuditClosesDeletedIssueRequiresRestoreAccess(t *testing.T) {
	t.Run("actor filter cannot stand in for caller", func(t *testing.T) {
		env, project, issue := setupClaimGateIssue(t, true)
		_, _, _, err := env.DB.CloseIssueWithEvents(t.Context(), issue.ID, "done", "closer", "Completed the work.", nil)
		require.NoError(t, err)
		acquireClaimGateIssue(t, env, project, issue, "holder")
		_, _, _, err = env.DB.SoftDeleteIssue(t.Context(), issue.ID, "holder", "")
		require.NoError(t, err)
		path := fmt.Sprintf("/api/v1/audit/closes?project_id=%d&issue=%s", project.ID, issue.UID)
		resp, body := envGetRaw(t, env, path+"&caller=holder&actor=closer")
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		var audit api.AuditClosesResponse
		require.NoError(t, json.Unmarshal(body, &audit.Body))
		require.Len(t, audit.Body.Rows, 1)
		require.Equal(t, "closer", audit.Body.Rows[0].Actor)
		for _, query := range []string{"&actor=holder", "&caller=other&actor=holder"} {
			resp, body = envGetRaw(t, env, path+query)
			assertAPIError(t, resp.StatusCode, body, http.StatusNotFound, "issue_not_found")
		}
	})

	t.Run("anonymous read-only", func(t *testing.T) {
		env, project, issue := anonymousDeletedHistoryFixture(t)
		path := fmt.Sprintf("/api/v1/audit/closes?project_id=%d&issue=%s&caller=tester", project.ID, issue.ShortID)
		resp, body := envGetRaw(t, env, path)
		assertAPIError(t, resp.StatusCode, body, http.StatusNotFound, "issue_not_found")
	})
}

// A soft-deleted issue's history is readable by callers the restore action
// would accept, and stays a 404 for callers it would refuse.
func TestPollProjectEventsIssueReadsSoftDeletedHistoryForRestoreCaller(t *testing.T) {
	deletedHistory := func(t *testing.T, env *testenv.Env, project db.Project, ref, query string) (int, []byte) {
		t.Helper()
		resp, body := envGetRaw(t, env, scopedProjectPath(project.ID, "events")+"?issue="+url.QueryEscape(ref)+query)
		return resp.StatusCode, body
	}

	t.Run("allowed caller reads history including the delete event", func(t *testing.T) {
		env, project, issue := setupClaimGateIssue(t, false)
		_, deleted, _, err := env.DB.SoftDeleteIssue(t.Context(), issue.ID, "tester", "")
		require.NoError(t, err)

		for _, ref := range []string{issue.ShortID, issue.UID, project.Name + "#" + issue.ShortID} {
			status, body := deletedHistory(t, env, project, ref, "&actor=tester")
			require.Equal(t, http.StatusOK, status, string(body))
			var page api.PollEventsBody
			require.NoError(t, json.Unmarshal(body, &page))
			types := make([]string, 0, len(page.Events))
			for _, event := range page.Events {
				types = append(types, event.Type)
			}
			require.Equal(t, []string{"issue.created", "issue.soft_deleted"}, types)
			require.Equal(t, deleted.ID, page.Events[1].EventID)
			require.Equal(t, "tester", page.Events[1].Actor)
		}
	})

	t.Run("claim holder naming itself reads history; other actors get 404", func(t *testing.T) {
		env, project, issue := setupClaimGateIssue(t, true)
		acquireClaimGateIssue(t, env, project, issue, "other")
		_, _, _, err := env.DB.SoftDeleteIssue(t.Context(), issue.ID, "other", "")
		require.NoError(t, err)

		restore, raw := envDoRaw(t, env, http.MethodPost, issuePathRef(project.ID, issue.ShortID, "actions/restore"),
			map[string]string{"actor": "agent"}, nil)
		assertAPIError(t, restore.StatusCode, raw, http.StatusConflict, "claim_denied")

		status, body := deletedHistory(t, env, project, issue.ShortID, "&actor=other")
		require.Equal(t, http.StatusOK, status, string(body))

		for _, query := range []string{"&actor=agent", ""} {
			status, body = deletedHistory(t, env, project, issue.ShortID, query)
			assertAPIError(t, status, body, http.StatusNotFound, "issue_not_found")
		}
	})

	t.Run("insecure-readonly anonymous caller gets 404", func(t *testing.T) {
		env, project, issue := anonymousDeletedHistoryFixture(t)

		// Naming an actor keeps actor validation from refusing on its own, so
		// only the read-only refusal can answer 404 here.
		status, body := deletedHistory(t, env, project, issue.ShortID, "&actor=tester")
		assertAPIError(t, status, body, http.StatusNotFound, "issue_not_found")
	})
}

// allowAllHostAccess is a host controller that allows every operation.
type allowAllHostAccess struct{}

func (allowAllHostAccess) Authorize(context.Context, daemon.HostAccessRequest) (daemon.HostAccessDecision, error) {
	return daemon.HostAccessDecision{
		TransactionFence: func(context.Context, db.Transaction) error { return nil },
	}, nil
}

// Under an embedded host access controller a soft-deleted issue's history is
// exactly what main answers: issue_not_found, even when the controller allows
// everything and even when the issue moved to a project that has since been
// archived, whose own error would otherwise show the issue exists. An active issue's history still reads.
func TestPollProjectEventsIssueDeletedHistoryIsNotFoundUnderHostAccess(t *testing.T) {
	cases := []struct {
		name          string
		movedArchived bool
	}{
		{name: "controller allows everything"},
		{name: "issue moved to an archived project", movedArchived: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbh := openTestDB(t)
			project, err := dbh.db.CreateProject(t.Context(), "host-history")
			require.NoError(t, err)
			target, err := dbh.db.CreateProject(t.Context(), "host-history-target")
			require.NoError(t, err)
			active, _, err := dbh.db.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "active", Author: "agent"})
			require.NoError(t, err)
			deleted, _, err := dbh.db.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "deleted", Author: "agent"})
			require.NoError(t, err)
			if tc.movedArchived {
				_, err = dbh.db.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
					IssueID: deleted.ID, FromProjectID: project.ID, ToProjectID: target.ID,
					IfMatchRev: deleted.Revision, Actor: "agent",
				})
				require.NoError(t, err)
			}
			_, _, _, err = dbh.db.SoftDeleteIssue(t.Context(), deleted.ID, "agent", "")
			require.NoError(t, err)
			if tc.movedArchived {
				_, _, err = dbh.db.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: target.ID, Actor: "agent", Force: true})
				require.NoError(t, err)
			}

			server := daemon.NewServer(daemon.ServerConfig{DB: dbh.db, StartedAt: dbh.now, HostAccess: allowAllHostAccess{}})
			t.Cleanup(func() { _ = server.Close() })
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := daemon.WithPrincipal(r.Context(), daemon.Principal{
					Kind: daemon.PrincipalHost, Subject: "host-user", Actor: "agent",
				})
				server.Handler().ServeHTTP(w, r.WithContext(ctx))
			}))
			t.Cleanup(ts.Close)

			get := func(ref string) (int, []byte) {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+scopedProjectPath(project.ID, "events")+"?issue="+url.QueryEscape(ref)+"&actor=agent", nil)
				require.NoError(t, err)
				resp, err := ts.Client().Do(req)
				require.NoError(t, err)
				defer func() { _ = resp.Body.Close() }()
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				return resp.StatusCode, body
			}

			status, body := get(active.ShortID)
			require.Equal(t, http.StatusOK, status, string(body))
			status, body = get(deleted.ShortID)
			assertAPIError(t, status, body, http.StatusNotFound, "issue_not_found")
		})
	}
}

func TestUISnapshotFormerTranscriptURL(t *testing.T) {
	svc, err := agentsview.NewService(config.ResolvedAgentsView{BrowserURL: "https://new.example", FormerURLs: []string{"https://old.example/base"}}, false)
	require.NoError(t, err)
	env := testenv.New(t, testenv.Option(func(cfg *daemon.ServerConfig) { cfg.AgentsView = svc }))
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue := createScopedHTTPTestIssue(t, env, project.ID, "Closed task", nil)
	_, closed, _, err := env.DB.CloseIssueWithEvents(t.Context(), issue.ID, "done", "tester", "Completed", nil)
	require.NoError(t, err)
	payload := `{"transcript":{"agent":"pi","session_id":"session-1","url":"https://old.example/base/sessions/pi/session-1"}}`
	insertRemoteIssueHistoryEvent(t, env, project, issue, "00000000000000000000000001", "7ZZZZZZZZZZZZZZZZZZZZZZZZZ", "issue.closed", closed[0].HLCPhysicalMS+1, 0, payload, closed[0].CreatedAt)
	path := "/api/v1/ui/snapshot?view=all-open&include_history=true&selected_issue_uid=" + issue.UID
	var etag string
	for range 2 {
		resp, body := envDoRaw(t, env, http.MethodGet, path, nil, nil)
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
	unchanged, _ := envDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"If-None-Match": etag})
	require.Equal(t, http.StatusNotModified, unchanged.StatusCode)
	// A restarted daemon with changed link targets must reject the old validator.
	changed, err := agentsview.NewService(config.ResolvedAgentsView{BrowserURL: "https://next.example", FormerURLs: []string{"https://old.example/base"}}, false)
	require.NoError(t, err)
	server := daemon.NewServer(daemon.ServerConfig{DB: env.DB, AgentsView: changed})
	t.Cleanup(func() { _ = server.Close() })
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	resp, body := envDoRaw(t, &testenv.Env{URL: ts.URL, HTTP: ts.Client()}, http.MethodGet, path, nil, map[string]string{"If-None-Match": etag})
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
