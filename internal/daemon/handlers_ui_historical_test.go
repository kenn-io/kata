package daemon_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

type historicalUIReferenceHostAccess struct {
	deniedProjectID int64
}

func TestUIIssueReferenceProjectSelector(t *testing.T) {
	dbh := openTestDB(t)
	project, err := dbh.db.CreateProject(t.Context(), "example")
	require.NoError(t, err)
	issue, _, err := dbh.db.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Target", Author: "worker"})
	require.NoError(t, err)
	collision, err := dbh.db.CreateProject(t.Context(), project.UID)
	require.NoError(t, err)
	collisionIssue, _, err := dbh.db.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: collision.ID, Title: "Collision", Author: "worker"})
	require.NoError(t, err)
	server := httptest.NewServer(testenv.NewServer(httpd.Config{DB: dbh.db, StartedAt: dbh.now}).Handler())
	t.Cleanup(server.Close)
	found := func(scope string, issue db.Issue, projectUID string) string {
		return fmt.Sprintf(`{"scope_project_uid":%q,"issue":{"uid":%q,"project_uid":%q}}`, scope, issue.UID, projectUID)
	}
	for _, tc := range []struct{ name, selector, ref, want string }{
		{"qualified", "", project.Name + "#" + issue.ShortID, fmt.Sprintf(`{"issue":{"uid":%q,"project_uid":%q}}`, issue.UID, project.UID)},
		{"name", project.Name, issue.ShortID, found(project.UID, issue, project.UID)},
		{"uid", collision.UID, collisionIssue.ShortID, found(collision.UID, collisionIssue, collision.UID)},
		{"ambiguous", project.UID, issue.ShortID, ""},
		{"qualified UID-shaped name", "", collision.Name + "#" + collisionIssue.ShortID, fmt.Sprintf(`{"issue":{"uid":%q,"project_uid":%q}}`, collisionIssue.UID, collision.UID)},
		{"qualified with another scope", project.Name, collision.Name + "#" + collisionIssue.ShortID, found(project.UID, collisionIssue, collision.UID)},
		{"full UID with another scope", project.Name, collisionIssue.UID, found(project.UID, collisionIssue, collision.UID)},
		{"unknown", "missing", issue.ShortID, ""},
		{"wrong qualifier", project.Name, "other#" + issue.ShortID, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := url.Values{"ref": {tc.ref}}
			if tc.selector != "" {
				query.Set("project", tc.selector)
			}
			status, body := getUIIssueReference(t, server, query)
			if tc.want == "" {
				require.Equal(t, http.StatusNotFound, status, body)
				return
			}
			require.Equal(t, http.StatusOK, status, body)
			require.JSONEq(t, tc.want, body)
		})
	}
	status, body := getUIIssueReference(t, server, url.Values{"project_id": {fmt.Sprint(project.ID)}, "project": {collision.Name}, "ref": {collisionIssue.UID}})
	require.Equal(t, http.StatusNotFound, status, body)
}

func (a historicalUIReferenceHostAccess) Authorize(_ context.Context, request httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
	if request.Operation.AllProjects || slices.Contains(request.Operation.ProjectIDs, a.deniedProjectID) {
		return httpd.HostAccessDecision{}, httpd.ErrHostAccessDenied
	}
	return httpd.HostAccessDecision{}, nil
}

func getUIIssueReference(t *testing.T, server *httptest.Server, query url.Values) (int, string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/ui/issue-reference?"+query.Encode(), nil)
	require.NoError(t, err)
	response, err := server.Client().Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, string(body)
}

func TestUIIssueReferenceHistoricalCurrentProject(t *testing.T) {
	for _, state := range []string{"active", "archived", "host-active", "host-denied", "host-source-denied", "host-source-allowed", "same-project-denied", "scope-denied"} {
		t.Run(state, func(t *testing.T) {
			dbh := openTestDB(t)
			source, err := dbh.db.CreateProject(t.Context(), "source-project")
			require.NoError(t, err)
			target, err := dbh.db.CreateProject(t.Context(), "target-project")
			require.NoError(t, err)
			issue, _, err := dbh.db.CreateIssue(t.Context(), db.CreateIssueParams{
				ProjectID: source.ID, Title: "Moved browser target", Author: "worker",
			})
			require.NoError(t, err)
			if state != "same-project-denied" {
				_, err = dbh.db.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
					IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID,
					IfMatchRev: issue.Revision, Actor: "worker",
				})
				require.NoError(t, err)
			}
			if state == "archived" {
				_, _, err = dbh.db.RemoveProject(t.Context(), db.RemoveProjectParams{
					ProjectID: target.ID, Actor: "worker", Force: true,
				})
				require.NoError(t, err)
			}
			cfg := httpd.Config{DB: dbh.db, StartedAt: dbh.now}
			host := state == "host-active" || state == "host-denied" || state == "host-source-denied" || state == "host-source-allowed" || state == "same-project-denied"
			if host {
				access := historicalUIReferenceHostAccess{}
				switch state {
				case "host-denied":
					access.deniedProjectID = target.ID
				case "same-project-denied", "host-source-denied":
					access.deniedProjectID = source.ID
				}
				cfg.HostAccess = access
			}
			server := testenv.NewServer(cfg)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if host {
					ctx := httpd.WithPrincipal(r.Context(), httpd.Principal{
						Kind: httpd.PrincipalHost, Subject: "host-user", Actor: "worker",
					})
					r = r.WithContext(ctx)
				}
				server.Handler().ServeHTTP(w, r)
			}))
			t.Cleanup(ts.Close)
			refs := []string{issue.ShortID, source.Name + "#" + issue.ShortID, issue.UID}
			qualifiedOnly := state == "host-source-denied" || state == "host-source-allowed"
			if qualifiedOnly {
				refs = []string{source.Name + "#" + issue.ShortID}
			}
			for _, ref := range refs {
				t.Run(ref, func(t *testing.T) {
					query := url.Values{"project_id": {fmt.Sprint(source.ID)}, "ref": {ref}}
					if qualifiedOnly {
						query.Del("project_id")
					}
					req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/v1/ui/issue-reference?"+query.Encode(), nil)
					require.NoError(t, err)
					if state == "scope-denied" {
						req.Header.Set("X-Kata-Project-Scope", fmt.Sprintf(`["%s"]`, source.UID))
					}
					response, err := ts.Client().Do(req)
					require.NoError(t, err)
					defer func() { _ = response.Body.Close() }()
					body, err := io.ReadAll(response.Body)
					require.NoError(t, err)
					if state != "active" && state != "host-active" && state != "host-source-allowed" {
						require.Equal(t, http.StatusNotFound, response.StatusCode, string(body))
						require.NotContains(t, string(body), issue.UID)
						require.NotContains(t, string(body), target.UID)
						return
					}
					require.Equal(t, http.StatusOK, response.StatusCode, string(body))
					require.JSONEq(t, fmt.Sprintf(`{"issue":{"uid":"%s","project_uid":"%s"}}`, issue.UID, target.UID), string(body))
				})
			}
		})
	}
}
