package daemon_test

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func TestIssueScopedTokenNarrowsListBeforeLimitAndHidesDirectLookups(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, env.DB, project.ID, "Root", nil)
	child := testfix.CreateIssue(t, env.DB, project.ID, "Child", &root)
	outside := testfix.CreateIssue(t, env.DB, project.ID, "Outside", nil)
	_, _, err = env.DB.AddLabelAndEvent(t.Context(), child.ID, db.LabelEventParams{
		EventType: "issue.labeled", Label: "inside", Actor: "coordinator",
	})
	require.NoError(t, err)
	_, _, err = env.DB.AddLabelAndEvent(t.Context(), outside.ID, db.LabelEventParams{
		EventType: "issue.labeled", Label: "outside", Actor: "coordinator",
	})
	require.NoError(t, err)
	expiresAt := time.Now().UTC().Add(time.Hour)
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "worker-token", Actor: "worker-a", AdminActor: db.BootstrapActor,
		Scope: &db.APITokenScope{
			Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID,
		},
		ExpiresAt: &expiresAt,
	})
	require.NoError(t, err)
	headers := map[string]string{"Authorization": "Bearer worker-token"}
	healthResp, healthBody := daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/health", nil, headers)
	require.Equalf(t, http.StatusOK, healthResp.StatusCode, "body: %s", healthBody)
	var health map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(healthBody, &health))
	require.NotContains(t, health, "db_path")

	resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet,
		"/api/v1/projects/"+strconv.FormatInt(project.ID, 10)+"/issues?limit=1", nil, headers)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	var listed struct {
		Issues []db.Issue `json:"issues"`
	}
	require.NoError(t, json.Unmarshal(body, &listed))
	require.Len(t, listed.Issues, 1)
	require.Equal(t, child.UID, listed.Issues[0].UID)

	var searched struct {
		Results []api.SearchHit `json:"results"`
	}
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet,
		"/api/v1/projects/"+strconv.FormatInt(project.ID, 10)+"/search?q=Root&mode=lexical&status=open", nil, headers)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	require.NoError(t, json.Unmarshal(body, &searched))
	require.Len(t, searched.Results, 1)
	require.Equal(t, root.UID, searched.Results[0].Issue.UID)

	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet,
		"/api/v1/projects/"+strconv.FormatInt(project.ID, 10)+"/search?q=Outside&mode=lexical&status=open", nil, headers)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	require.NoError(t, json.Unmarshal(body, &searched))
	require.Empty(t, searched.Results)

	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/ready?limit=1", nil, headers)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	require.NoError(t, json.Unmarshal(body, &listed))
	require.Len(t, listed.Issues, 1)
	require.Equal(t, child.UID, listed.Issues[0].UID)

	for _, tc := range []struct {
		ref  string
		want int
	}{
		{ref: root.ShortID, want: http.StatusOK},
		{ref: child.ShortID, want: http.StatusOK},
		{ref: outside.ShortID, want: http.StatusNotFound},
		{ref: "01ZZZZZZZZZZZZZZZZZZZZZZZZ", want: http.StatusNotFound},
	} {
		resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet,
			"/api/v1/projects/"+strconv.FormatInt(project.ID, 10)+"/issues/"+tc.ref, nil, headers)
		require.Equal(t, tc.want, resp.StatusCode)
		if tc.want == http.StatusNotFound {
			require.NotContains(t, string(body), project.Name)
			require.NotContains(t, string(body), "project#id")
		}
	}
	resp, _ = daemontest.EnvDoRaw(t, env, http.MethodGet,
		"/api/v1/projects/"+strconv.FormatInt(project.ID, 10)+"/issues/"+outside.ShortID+"/lease",
		nil, headers)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet,
		"/api/v1/projects/"+strconv.FormatInt(project.ID, 10)+"/labels", nil, headers)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	require.Contains(t, string(body), `"inside"`)
	require.NotContains(t, string(body), `"outside"`)
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPost,
		"/api/v1/projects/"+strconv.FormatInt(project.ID, 10)+"/issues/"+child.ShortID+"/actions/close",
		map[string]any{
			"reason": "duplicate", "message": "Same delegated work is tracked elsewhere.",
			"evidence": []map[string]any{{"type": "duplicate-of", "issue_ref": outside.ShortID}},
		}, headers)
	daemontest.AssertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
}
