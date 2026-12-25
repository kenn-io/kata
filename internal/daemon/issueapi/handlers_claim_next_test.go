package issueapi_test

import (
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	katauid "go.kenn.io/kata/internal/uid"
)

func TestClaimNextReadyValidation(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.MakeProject(t, env, "", "example-project")
	for _, body := range []map[string]any{
		{"actor": "alice", "ttl_seconds": 300, "labels": []string{"Queue"}},
		{"actor": "alice", "ttl_seconds": 300, "exclude_labels": []string{" paused"}},
		{"actor": "  ", "ttl_seconds": 300}, {"actor": "alice", "ttl_seconds": 59}, {"actor": "alice", "ttl_seconds": 86401},
	} {
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(pid)+"/ready/actions/claim", body, nil)
		require.Equal(t, 400, resp.StatusCode, string(raw))
	}
}

func TestClaimNextReadyReplay(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.MakeProject(t, env, "", "example-project")
	path := daemontest.ProjectPath(pid) + "/ready/actions/claim"
	headers := map[string]string{"Idempotency-Key": "run"}
	body := map[string]any{"actor": "alice", "ttl_seconds": 300, "labels": []string{"api", "queue"}, "exclude_labels": []string{"paused", "later"}}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.JSONEq(t, `{"issue":null,"changed":false,"held":false}`, string(raw))

	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "ready", Author: "tester", Labels: []string{"api", "queue"}})
	require.NoError(t, err)
	daemontest.MakeIssue(t, env, pid, "outside filter")
	_, _, err = env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid, Title: "excluded", Author: "tester", Labels: []string{"api", "queue", "paused"}, Priority: new(int64(0)),
	})
	require.NoError(t, err)

	claim := func() api.ClaimNextReadyIssueResponseBody {
		t.Helper()
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
		require.Equal(t, 200, resp.StatusCode, string(raw))
		var out api.ClaimNextReadyIssueResponseBody
		require.NoError(t, json.Unmarshal(raw, &out))
		require.NotNil(t, out.Issue)
		require.Equal(t, issue.UID, out.Issue.UID)
		return out
	}
	first := claim()
	require.True(t, first.Changed)
	require.True(t, first.Held)
	require.NotEmpty(t, first.Issue.QualifiedID)
	require.ElementsMatch(t, []string{"api", "queue"}, first.Issue.Labels)
	require.NotNil(t, first.Issue.Owner)
	require.Equal(t, "alice", *first.Issue.Owner)
	require.NotNil(t, first.Issue.AssignmentExpiresOn)
	body["labels"] = []string{"queue", "api", "api"}
	body["exclude_labels"] = []string{"later", "paused", "later"}
	retry := claim()
	require.False(t, retry.Changed)
	require.Equal(t, first.Issue.AssignmentExpiresOn, retry.Issue.AssignmentExpiresOn)
	require.True(t, retry.Held)
	_, _, _, err = env.DB.UpdateOwner(t.Context(), issue.ID, nil, "alice")
	require.NoError(t, err)
	require.False(t, claim().Held)
	_, _, _, err = env.DB.UpdateOwner(t.Context(), issue.ID, new("alice"), "alice")
	require.NoError(t, err)
	require.True(t, claim().Held)
	for field, value := range map[string]any{"actor": "bob", "ttl_seconds": 301, "labels": []string{}, "exclude_labels": []string{"paused"}} {
		old := body[field]
		body[field] = value
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
		daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "idempotency_mismatch")
		body[field] = old
	}
	_, _, _, err = env.DB.SoftDeleteIssue(t.Context(), issue.ID, "alice", "duplicate")
	require.NoError(t, err)
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "idempotency_unavailable")
}

func TestClaimNextReadyScoped(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := daemontest.MakeIssue(t, env, project.ID, "visible")
	hidden := daemontest.MakeIssue(t, env, project.ID, "outside subtree")
	daemontest.NewScopedTokens(t, env, project, root)
	path := daemontest.ProjectPath(project.ID) + "/ready/actions/claim"
	headers := map[string]string{"Authorization": "Bearer worker-token", "Idempotency-Key": "run"}
	body := map[string]any{"actor": "spoof", "ttl_seconds": 300}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	var out api.ClaimNextReadyIssueResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	require.NotNil(t, out.Issue)
	require.Equal(t, root.UID, out.Issue.UID)
	require.NotNil(t, out.Issue.Owner)
	require.Equal(t, "worker-a", *out.Issue.Owner)
	headers["Authorization"] = "Bearer coordinator-token"
	headers["Idempotency-Key"] = "another"
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), hidden.UID)
	headers["Authorization"] = "Bearer worker-token"
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "idempotency_unavailable")
	require.NotContains(t, string(raw), hidden.UID)
}

func TestClaimNextReadyEnrollmentRequiresAllGrants(t *testing.T) {
	for _, caps := range []string{"claim,pull", "claim,push", "pull,push"} {
		t.Run(caps, func(t *testing.T) {
			hub := testenv.New(t)
			hp, issue := daemontest.CreateClaimHubIssue(t, hub)
			spokeUID, err := katauid.New()
			require.NoError(t, err)
			token := daemontest.CreateClaimEnrollment(t, hub, hp.ID, spokeUID, caps).Token
			resp, raw := daemontest.EnvDoRaw(t, hub, http.MethodPost, daemontest.ProjectPath(hp.ID)+"/ready/actions/claim", map[string]any{"actor": "tester", "ttl_seconds": 300}, map[string]string{"Authorization": "Bearer " + token})
			daemontest.AssertAPIError(t, resp.StatusCode, raw, 403, "auth_invalid")
			current, err := hub.DB.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			require.Nil(t, current.Owner)
		})
	}
}
