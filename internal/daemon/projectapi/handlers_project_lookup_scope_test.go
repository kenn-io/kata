package projectapi_test

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func TestIssueScopedProjectLookupHidesMetadata(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	_, err = env.DB.PatchProjectMetadata(t.Context(), db.PatchProjectMetadataIn{
		ProjectID: project.ID, Actor: "owner", Patch: map[string]jsontext.Value{"private": jsontext.Value(`"hidden-value"`)},
	})
	require.NoError(t, err)
	root := testfix.CreateIssue(t, env.DB, project.ID, "Root", nil)
	daemontest.NewScopedTokens(t, env, project, root)
	headers := map[string]string{"Authorization": "Bearer worker-token"}

	ownerResp, ownerBody := daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/projects/resolve?name=example-project", nil, map[string]string{"Authorization": "Bearer bootstrap-token"})
	require.Equal(t, http.StatusOK, ownerResp.StatusCode, string(ownerBody))
	require.Contains(t, string(ownerBody), "hidden-value")
	showResp, showBody := daemontest.EnvDoRaw(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d", project.ID), nil, headers)
	require.Equal(t, http.StatusOK, showResp.StatusCode, string(showBody))
	lookupResp, lookupBody := daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/projects/resolve?name=example-project", nil, headers)
	require.Equal(t, http.StatusOK, lookupResp.StatusCode, string(lookupBody))
	var show, lookup struct {
		Project map[string]any `json:"project"`
	}
	require.NoError(t, json.Unmarshal(showBody, &show))
	require.NoError(t, json.Unmarshal(lookupBody, &lookup))
	require.Equal(t, show.Project, lookup.Project)
}

func TestReadProjectByNameHostScope(t *testing.T) {
	dbh := daemontest.OpenTestDB(t)
	allowed, err := dbh.Db.CreateProject(t.Context(), "allowed-project")
	require.NoError(t, err)
	denied, err := dbh.Db.CreateProject(t.Context(), "denied-project")
	require.NoError(t, err)
	server := testenv.NewServer(httpd.Config{DB: dbh.Db, StartedAt: dbh.Now, HostAccess: daemontest.HistoricalUIReferenceHostAccess{DeniedProjectID: denied.ID}})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := httpd.WithPrincipal(r.Context(), httpd.Principal{Kind: httpd.PrincipalHost, Subject: "host-user", Actor: "worker"})
		server.Handler().ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(ts.Close)
	var deniedBody []byte
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/api/v1/projects/resolve?name=allowed-project", http.StatusOK},
		{"/api/v1/projects/resolve?name=denied-project", http.StatusNotFound},
		{"/api/v1/projects/resolve?name=missing-project", http.StatusNotFound},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+tc.path, nil)
		require.NoError(t, err)
		resp, err := ts.Client().Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, tc.status, resp.StatusCode, string(body))
		if tc.status == http.StatusOK {
			require.Contains(t, string(body), allowed.Name)
		} else if deniedBody == nil {
			deniedBody = body
		} else {
			require.JSONEq(t, string(deniedBody), string(body))
		}
	}
}

func TestReviewScopedLookupDoesNotRevealOtherProjectNames(t *testing.T) {
	env := testenv.New(t)
	f := daemontest.NewProjectAccessFixture(t, env.DB)
	daemontest.NewScopedTokens(t, env, f.Public, f.Visible)
	for _, tc := range []struct {
		name, actor string
		headers     map[string]string
	}{
		{"issue scope", "", map[string]string{"Authorization": "Bearer worker-token"}},
		{"nonmember", "nonmember", nil},
		{"narrowed owner", "admin", map[string]string{daemontest.RequestProjectScopeHeader: daemontest.RequestScopeValue(t, f.Public.UID)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, _, body := f.Request(t, http.MethodGet, "/api/v1/projects/resolve?name="+f.Public.Name, tc.actor, nil, tc.headers)
			require.Equal(t, http.StatusOK, status, string(body))
			require.Contains(t, string(body), f.Public.Name)
			denied, _, deniedBody := f.Request(t, http.MethodGet, "/api/v1/projects/resolve?name="+f.Private.Name, tc.actor, nil, tc.headers)
			missing, _, missingBody := f.Request(t, http.MethodGet, "/api/v1/projects/resolve?name=missing-project", tc.actor, nil, tc.headers)
			require.Equal(t, http.StatusNotFound, denied, string(deniedBody))
			require.Equal(t, http.StatusNotFound, missing, string(missingBody))
			require.Equal(t, string(deniedBody), string(missingBody))
		})
	}
	status, _, body := f.Request(t, http.MethodGet, "/api/v1/projects/resolve?name=missing-project", "admin", nil, nil)
	require.Equal(t, http.StatusNotFound, status, string(body))
	require.Contains(t, string(body), "project_not_initialized")
}

func TestResolveHiddenArchivedMatchesMissing(t *testing.T) {
	env := testenv.New(t)
	f := daemontest.NewProjectAccessFixture(t, env.DB)
	requests := []map[string]any{
		{"alias": map[string]any{"identity": "github.com/example/target-project", "kind": "git"}},
		{"name": "target-project"},
	}
	var missingBodies [][]byte
	for _, request := range requests {
		missing, _, body := f.Request(t, http.MethodPost, "/api/v1/projects/resolve", "nonmember", request, nil)
		require.Equal(t, http.StatusNotFound, missing, string(body))
		missingBodies = append(missingBodies, body)
	}

	project, err := env.DB.CreateProject(t.Context(), "target-project")
	require.NoError(t, err)
	_, _, err = env.DB.SetProjectAccessPolicy(t.Context(), db.ProjectAccessPolicy{ProjectUID: project.UID, Visibility: "teams", TeamUIDs: []string{f.Team.UID}}, "admin")
	require.NoError(t, err)
	_, _, err = env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: project.ID, Actor: "admin", Force: true})
	require.NoError(t, err)

	for i, request := range requests {
		denied, _, deniedBody := f.Request(t, http.MethodPost, "/api/v1/projects/resolve", "nonmember", request, nil)
		require.Equal(t, http.StatusNotFound, denied, string(deniedBody))
		require.JSONEq(t, string(missingBodies[i]), string(deniedBody))
		owner, _, ownerBody := f.Request(t, http.MethodPost, "/api/v1/projects/resolve", "admin", request, nil)
		require.Equal(t, http.StatusNotFound, owner, string(ownerBody))
		require.Contains(t, string(ownerBody), fmt.Sprintf("kata projects restore id:%d", project.ID))
	}
}
