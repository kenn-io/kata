package eventapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

// The issue history contract filters before limit and acknowledges the resolved
// subject even on the final empty page, so clients can reject older daemons.
func TestPollProjectEventsIssuePagination(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	daemontest.MakeIssue(t, env, project.ID, "Unrelated before")
	issue, created := daemontest.MakeIssueWithEvent(t, env, project.ID, "Subject")
	daemontest.MakeIssue(t, env, project.ID, "Unrelated between")
	_, commented, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "Progress"})
	require.NoError(t, err)
	for _, ref := range []string{issue.ShortID, issue.UID, project.Name + "#" + issue.ShortID} {
		after := int64(0)
		for _, want := range []int64{created.ID, commented.ID, 0} {
			resp, body := daemontest.EnvGetRaw(t, env, fmt.Sprintf("%s?issue=%s&after_id=%d&limit=1", daemontest.ScopedProjectPath(project.ID, "events"), url.QueryEscape(ref), after))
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
	foreign := daemontest.MakeIssue(t, env, other.ID, "Foreign")
	for _, ref := range []string{"invalid!", foreign.UID, other.Name + "#" + foreign.ShortID} {
		resp, body := daemontest.EnvGetRaw(t, env, daemontest.ScopedProjectPath(project.ID, "events")+"?issue="+url.QueryEscape(ref))
		require.Equal(t, http.StatusNotFound, resp.StatusCode, string(body))
	}
	for _, suffix := range []string{"&limit=0", "&after_id=-1"} {
		resp, _ := daemontest.EnvGetRaw(t, env, daemontest.ScopedProjectPath(project.ID, "events")+"?issue="+issue.UID+suffix)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	}
	_, err = env.DB.PurgeIssue(t.Context(), foreign.ID, "tester", nil)
	require.NoError(t, err)
	// Purging another issue in this project leaves the subject's history
	// readable, both fresh and from a cursor held across the purge.
	doomed := daemontest.MakeIssue(t, env, project.ID, "Doomed")
	_, err = env.DB.PurgeIssue(t.Context(), doomed.ID, "tester", nil)
	require.NoError(t, err)
	for after, want := range map[int64][]int64{0: {created.ID, commented.ID}, created.ID: {commented.ID}} {
		resp, body := daemontest.EnvGetRaw(t, env, fmt.Sprintf("%s?issue=%s&after_id=%d", daemontest.ScopedProjectPath(project.ID, "events"), issue.UID, after))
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
	root := testfix.CreateIssue(t, env.DB, project.ID, "Root", nil)
	hidden := testfix.CreateIssue(t, env.DB, project.ID, "Hidden", nil)
	other := testfix.CreateIssue(t, env.DB, project.ID, "Other hidden peer", nil)
	daemontest.NewScopedTokens(t, env, project, root)
	headers := map[string]string{"Authorization": "Bearer worker-token"}
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, daemontest.ScopedProjectPath(project.ID, "events")+"?issue="+hidden.UID, nil, headers)
	require.Equal(t, http.StatusNotFound, resp.StatusCode, string(body))
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	// Each hidden-peer link is omitted from history. A visible comment after
	// multiple omitted pages must still fill this limit=1 response.
	for range 2 {
		peer := testfix.CreateIssue(t, env.DB, project.ID, "Hidden peer", nil)
		resp, body = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ScopedProjectPath(project.ID, "issues/"+root.ShortID+"/links"),
			map[string]any{"actor": "coordinator", "type": "blocks", "to_ref": peer.UID}, map[string]string{"Authorization": "Bearer coordinator-token"})
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	}
	// A hidden link's type must not be inferable from an empty page's cursor.
	history := fmt.Sprintf("%s?issue=%s&after_id=%d&limit=1", daemontest.ScopedProjectPath(project.ID, "events"), root.UID, after)
	hiddenCursor := func(prefix string) int64 {
		t.Helper()
		resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, history+"&type="+prefix, nil, headers)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		var page api.PollEventsBody
		require.NoError(t, json.Unmarshal(body, &page))
		require.Empty(t, page.Events)
		return page.NextAfterID
	}
	require.Equal(t, hiddenCursor("issue.linked"), hiddenCursor("issue.unlinked"))
	_, comment, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: root.ID, Author: "tester", Body: "Visible progress"})
	require.NoError(t, err)
	require.Equal(t, comment.ID, hiddenCursor("issue.linked"))
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet, history, nil, headers)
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
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.ScopedProjectPath(project.ID, "issues/"+root.ShortID),
		map[string]any{"actor": "coordinator", "links_delta": map[string]any{"add_related": []string{hidden.UID, other.UID}}},
		map[string]string{"Authorization": "Bearer coordinator-token"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Contains(t, string(body), "issue.links_changed")
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet, fmt.Sprintf("%s?issue=%s&after_id=%d&limit=1", daemontest.ScopedProjectPath(project.ID, "events"), root.UID, comment.ID), nil, headers)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	page = api.PollEventsBody{}
	require.NoError(t, json.Unmarshal(body, &page))
	require.False(t, page.ResetRequired)
	require.Len(t, page.Events, 1, string(body))
	require.Equal(t, "issue.links_changed", page.Events[0].Type)
	require.Empty(t, page.Events[0].Payload)
	require.NotContains(t, string(body), hidden.UID)
}

func TestPollProjectEventsIssueReturnsEffectiveCloseEvent(t *testing.T) {
	t.Run("federated tie keeps origin identity private", func(t *testing.T) {
		env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
		project, err := env.DB.CreateProject(t.Context(), "example-project")
		require.NoError(t, err)
		issue := testfix.CreateIssue(t, env.DB, project.ID, "Close evidence", nil)
		daemontest.NewScopedTokens(t, env, project, issue)
		_, closedEvents, changed, err := env.DB.CloseIssueWithEvents(t.Context(), issue.ID, "done", "tester", "Completed with a source close event.", nil)
		require.NoError(t, err)
		require.True(t, changed)
		require.Len(t, closedEvents, 1)

		remoteUID := "00000000000000000000000001"
		remoteOrigin := "7ZZZZZZZZZZZZZZZZZZZZZZZZZ"
		daemontest.InsertRemoteIssueHistoryEvent(t, env, project, issue, remoteUID, remoteOrigin, "issue.closed",
			closedEvents[0].HLCPhysicalMS, closedEvents[0].HLCCounter,
			`{"reason":"done","evidence":[{"type":"commit","sha":"0123456789abcdef0123456789abcdef01234567"}]}`,
			closedEvents[0].CreatedAt)

		path := fmt.Sprintf("%s?issue=%s&include_effective_close_event_uid=true", daemontest.ScopedProjectPath(project.ID, "events"), url.QueryEscape(issue.UID))
		resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"Authorization": "Bearer worker-token"})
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
		issue := testfix.CreateIssue(t, env.DB, project.ID, "Provider status", nil)
		daemontest.NewScopedTokens(t, env, project, issue)
		_, closedEvents, changed, err := env.DB.CloseIssueWithEvents(t.Context(), issue.ID, "done", "tester", "Completed with evidence.", nil)
		require.NoError(t, err)
		require.True(t, changed)
		require.Len(t, closedEvents, 1)
		baseHLC := closedEvents[0].HLCPhysicalMS
		origin := "7ZZZZZZZZZZZZZZZZZZZZZZZZZ"
		createdAt := closedEvents[0].CreatedAt
		daemontest.InsertRemoteIssueHistoryEvent(t, env, project, issue, "00000000000000000000000002", origin, "issue.updated",
			baseHLC+1, 0, `{"status":"open"}`, createdAt)
		daemontest.InsertRemoteIssueHistoryEvent(t, env, project, issue, "00000000000000000000000003", origin, "issue.snapshot",
			baseHLC+2, 0, `{"uid":"`+issue.UID+`","short_id":"`+issue.ShortID+`","title":"Provider status","body":"","author":"`+issue.Author+`","status":"closed","metadata":{},"created_at":"`+issue.CreatedAt.UTC().Format(db.EventTimestampFormat)+`"}`, createdAt)

		path := fmt.Sprintf("%s?issue=%s&include_effective_close_event_uid=true", daemontest.ScopedProjectPath(project.ID, "events"), url.QueryEscape(issue.UID))
		resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"Authorization": "Bearer worker-token"})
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
		issue := testfix.CreateIssue(t, env.DB, visible.ID, "Moved close evidence", nil)
		daemontest.NewScopedTokens(t, env, visible, issue)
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
		daemontest.InsertRemoteIssueHistoryEvent(t, env, hidden, issue, "00000000000000000000000004", origin, "issue.updated",
			closedEvents[0].HLCPhysicalMS+100, 0, `{"status":"open"}`, createdAt)
		const hiddenCloseUID = "00000000000000000000000005"
		daemontest.InsertRemoteIssueHistoryEvent(t, env, hidden, issue, hiddenCloseUID, origin, "issue.closed",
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

		path := fmt.Sprintf("%s?issue=%s&include_effective_close_event_uid=true", daemontest.ScopedProjectPath(visible.ID, "events"), url.QueryEscape(issue.UID))
		resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"Authorization": "Bearer worker-token"})
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &raw))
		_, hasEffectiveClose := raw["effective_close_event_uid"]
		require.False(t, hasEffectiveClose, string(body))
		require.NotContains(t, string(body), hiddenCloseUID)
	})
}

func anonymousDeletedHistoryFixture(t *testing.T) (*testenv.Env, db.Project, db.Issue) {
	t.Helper()
	env := testenv.New(t, testenv.WithInsecureReadonly())
	project, issue, _ := daemontest.SetupClaimGateProject(t, env, false)
	_, _, _, err := env.DB.SoftDeleteIssue(t.Context(), issue.ID, "tester", "")
	require.NoError(t, err)
	return env, project, issue
}

func TestAuditClosesDeletedIssueRequiresRestoreAccess(t *testing.T) {
	t.Run("actor filter cannot stand in for caller", func(t *testing.T) {
		env, project, issue := daemontest.SetupClaimGateIssue(t, true)
		_, _, _, err := env.DB.CloseIssueWithEvents(t.Context(), issue.ID, "done", "closer", "Completed the work.", nil)
		require.NoError(t, err)
		daemontest.AcquireClaimGateIssue(t, env, project, issue, "holder")
		_, _, _, err = env.DB.SoftDeleteIssue(t.Context(), issue.ID, "holder", "")
		require.NoError(t, err)
		path := fmt.Sprintf("/api/v1/audit/closes?project_id=%d&issue=%s", project.ID, issue.UID)
		resp, body := daemontest.EnvGetRaw(t, env, path+"&caller=holder&actor=closer")
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		var audit api.AuditClosesResponse
		require.NoError(t, json.Unmarshal(body, &audit.Body))
		require.Len(t, audit.Body.Rows, 1)
		require.Equal(t, "closer", audit.Body.Rows[0].Actor)
		for _, query := range []string{"&actor=holder", "&caller=other&actor=holder"} {
			resp, body = daemontest.EnvGetRaw(t, env, path+query)
			daemontest.AssertAPIError(t, resp.StatusCode, body, http.StatusNotFound, "issue_not_found")
		}
	})

	t.Run("anonymous read-only", func(t *testing.T) {
		env, project, issue := anonymousDeletedHistoryFixture(t)
		path := fmt.Sprintf("/api/v1/audit/closes?project_id=%d&issue=%s&caller=tester", project.ID, issue.ShortID)
		resp, body := daemontest.EnvGetRaw(t, env, path)
		daemontest.AssertAPIError(t, resp.StatusCode, body, http.StatusNotFound, "issue_not_found")
	})
}

// A soft-deleted issue's history is readable by callers the restore action
// would accept, and stays a 404 for callers it would refuse.
func TestPollProjectEventsIssueReadsSoftDeletedHistoryForRestoreCaller(t *testing.T) {
	deletedHistory := func(t *testing.T, env *testenv.Env, project db.Project, ref, query string) (int, []byte) {
		t.Helper()
		resp, body := daemontest.EnvGetRaw(t, env, daemontest.ScopedProjectPath(project.ID, "events")+"?issue="+url.QueryEscape(ref)+query)
		return resp.StatusCode, body
	}

	t.Run("allowed caller reads history including the delete event", func(t *testing.T) {
		env, project, issue := daemontest.SetupClaimGateIssue(t, false)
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
		env, project, issue := daemontest.SetupClaimGateIssue(t, true)
		daemontest.AcquireClaimGateIssue(t, env, project, issue, "other")
		_, _, _, err := env.DB.SoftDeleteIssue(t.Context(), issue.ID, "other", "")
		require.NoError(t, err)

		restore, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(project.ID, issue.ShortID, "actions/restore"),
			map[string]string{"actor": "agent"}, nil)
		daemontest.AssertAPIError(t, restore.StatusCode, raw, http.StatusConflict, "claim_denied")

		status, body := deletedHistory(t, env, project, issue.ShortID, "&actor=other")
		require.Equal(t, http.StatusOK, status, string(body))

		for _, query := range []string{"&actor=agent", ""} {
			status, body = deletedHistory(t, env, project, issue.ShortID, query)
			daemontest.AssertAPIError(t, status, body, http.StatusNotFound, "issue_not_found")
		}
	})

	t.Run("insecure-readonly anonymous caller gets 404", func(t *testing.T) {
		env, project, issue := anonymousDeletedHistoryFixture(t)

		// Naming an actor keeps actor validation from refusing on its own, so
		// only the read-only refusal can answer 404 here.
		status, body := deletedHistory(t, env, project, issue.ShortID, "&actor=tester")
		daemontest.AssertAPIError(t, status, body, http.StatusNotFound, "issue_not_found")
	})
}

// allowAllHostAccess is a host controller that allows every operation.
type allowAllHostAccess struct{}

func (allowAllHostAccess) Authorize(context.Context, httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
	return httpd.HostAccessDecision{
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
			dbh := daemontest.OpenTestDB(t)
			project, err := dbh.Db.CreateProject(t.Context(), "host-history")
			require.NoError(t, err)
			target, err := dbh.Db.CreateProject(t.Context(), "host-history-target")
			require.NoError(t, err)
			active, _, err := dbh.Db.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "active", Author: "agent"})
			require.NoError(t, err)
			deleted, _, err := dbh.Db.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "deleted", Author: "agent"})
			require.NoError(t, err)
			if tc.movedArchived {
				_, err = dbh.Db.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
					IssueID: deleted.ID, FromProjectID: project.ID, ToProjectID: target.ID,
					IfMatchRev: deleted.Revision, Actor: "agent",
				})
				require.NoError(t, err)
			}
			_, _, _, err = dbh.Db.SoftDeleteIssue(t.Context(), deleted.ID, "agent", "")
			require.NoError(t, err)
			if tc.movedArchived {
				_, _, err = dbh.Db.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: target.ID, Actor: "agent", Force: true})
				require.NoError(t, err)
			}

			server := testenv.NewServer(httpd.Config{DB: dbh.Db, StartedAt: dbh.Now, HostAccess: allowAllHostAccess{}})
			t.Cleanup(func() { _ = server.Close() })
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := httpd.WithPrincipal(r.Context(), httpd.Principal{
					Kind: httpd.PrincipalHost, Subject: "host-user", Actor: "agent",
				})
				server.Handler().ServeHTTP(w, r.WithContext(ctx))
			}))
			t.Cleanup(ts.Close)

			get := func(ref string) (int, []byte) {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+daemontest.ScopedProjectPath(project.ID, "events")+"?issue="+url.QueryEscape(ref)+"&actor=agent", nil)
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
			daemontest.AssertAPIError(t, status, body, http.StatusNotFound, "issue_not_found")
		})
	}
}
