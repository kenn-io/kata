package webapi_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func TestUIIssueReferenceRejectsMovedArchivedProject(t *testing.T) {
	env := testenv.New(t)
	source, target, issue := daemontest.SeedMovePair(t, env)
	_, err := env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)
	_, _, err = env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: target.ID, Actor: "worker", Force: true})
	require.NoError(t, err)
	response, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, fmt.Sprintf("/api/v1/ui/issue-reference?project_id=%d&ref=%s", source.ID, issue.ShortID), nil, nil)
	daemontest.AssertAPIError(t, response.StatusCode, raw, http.StatusNotFound, "project_not_found")
}

func TestUIIssueReferenceChecksMovedProjectAccess(t *testing.T) {
	dbh := daemontest.OpenTestDB(t)
	store := dbh.Db
	source, err := store.CreateProject(t.Context(), "source-project")
	require.NoError(t, err)
	target, err := store.CreateProject(t.Context(), "target-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "moved issue", Author: "worker"})
	require.NoError(t, err)
	_, err = store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)
	access := &daemontest.ScopedUIReferencesHostAccess{DeniedProjectID: target.ID}
	server := testenv.NewServer(httpd.Config{DB: store, StartedAt: dbh.Now, HostAccess: access})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := httpd.WithPrincipal(r.Context(), httpd.Principal{Kind: httpd.PrincipalHost, Subject: "example-user", Actor: "worker"})
		server.Handler().ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(local.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("%s/api/v1/ui/issue-reference?project_id=%d&ref=%s", local.URL, source.ID, issue.ShortID), nil)
	require.NoError(t, err)
	response, err := local.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, response.StatusCode, string(raw))
	require.NotEmpty(t, access.Requests)
	require.ElementsMatch(t, []int64{source.ID, target.ID}, access.Requests[len(access.Requests)-1].Operation.ProjectIDs)
}

func TestUIIssueReferenceHidesRestrictedProjectName(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	allowed, err := env.DB.CreateProject(t.Context(), "allowed")
	require.NoError(t, err)
	restricted, err := env.DB.CreateProject(t.Context(), "restricted")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, env.DB, allowed.ID, "Root", nil)
	hidden := testfix.CreateIssue(t, env.DB, restricted.ID, "Hidden", nil)
	expires := time.Now().UTC().Add(time.Hour)
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "worker-token", Actor: "worker-a", AdminActor: db.BootstrapActor,
		Scope: &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: allowed.UID, RootIssueUID: root.UID}, ExpiresAt: &expires,
	})
	require.NoError(t, err)
	server := testenv.NewServer(httpd.Config{DB: env.DB, StartedAt: time.Now(), HostAccess: daemontest.HistoricalUIReferenceHostAccess{DeniedProjectID: restricted.ID}})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := httpd.WithPrincipal(r.Context(), httpd.Principal{Kind: httpd.PrincipalHost, Subject: "host-user", Actor: "worker"})
		server.Handler().ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(ts.Close)
	hostEnv := *env
	hostEnv.URL, hostEnv.HTTP = ts.URL, ts.Client()
	for name, tc := range map[string]struct {
		env     *testenv.Env
		headers map[string]string
	}{
		"host":          {env: &hostEnv},
		"project scope": {env: env, headers: map[string]string{"Authorization": "Bearer bootstrap-token", "X-Kata-Project-Scope": `["` + allowed.UID + `"]`}},
		"issue scope":   {env: env, headers: map[string]string{"Authorization": "Bearer worker-token"}},
	} {
		t.Run(name, func(t *testing.T) {
			var bodies []string
			for _, project := range []string{"restricted", "missing"} {
				ref := "abc4"
				if project == "restricted" {
					ref = hidden.ShortID
				}
				query := url.Values{"project": {project}, "ref": {ref}}
				resp, body := daemontest.EnvDoRaw(t, tc.env, http.MethodGet, "/api/v1/ui/issue-reference?"+query.Encode(), nil, tc.headers)
				require.Equal(t, http.StatusNotFound, resp.StatusCode, string(body))
				bodies = append(bodies, string(body))
			}
			require.JSONEq(t, bodies[0], bodies[1])
			query := url.Values{"project": {allowed.Name}, "ref": {root.ShortID}}
			resp, body := daemontest.EnvDoRaw(t, tc.env, http.MethodGet, "/api/v1/ui/issue-reference?"+query.Encode(), nil, tc.headers)
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			require.Contains(t, string(body), root.UID)
			query.Set("ref", hidden.UID)
			resp, body = daemontest.EnvDoRaw(t, tc.env, http.MethodGet, "/api/v1/ui/issue-reference?"+query.Encode(), nil, tc.headers)
			require.Equal(t, http.StatusNotFound, resp.StatusCode, string(body))
		})
	}
	t.Run("issue outside subtree", func(t *testing.T) {
		outside := testfix.CreateIssue(t, env.DB, allowed.ID, "Outside", nil)
		headers := map[string]string{"Authorization": "Bearer worker-token"}
		t.Run("project name", func(t *testing.T) {
			resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/ui/issue-reference?project="+url.QueryEscape(allowed.Name)+"&ref="+url.QueryEscape(outside.ShortID), nil, headers)
			require.Equal(t, http.StatusNotFound, resp.StatusCode, string(body))
			var result struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(body, &result))
			require.Equal(t, "not_found", result.Error.Code)
			require.Equal(t, "resource not found", result.Error.Message)
		})
	})
}
