package issueapi_test

import (
	"encoding/json/v2"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestClaimNextReadyEmptyThenClaim(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.MakeProject(t, env, "", "example-project")
	path := daemontest.ProjectPath(pid) + "/ready/actions/claim"
	headers := map[string]string{"Idempotency-Key": "run-1"}
	body := map[string]any{"actor": "alice", "ttl_seconds": 300, "labels": []string{"queue", "api"}, "exclude_labels": []string{"paused"}}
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
	// An empty result leaves the key unused, so retrying it selects again.
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), `"held":true`)
	var out api.ClaimNextReadyIssueResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	require.True(t, out.Changed)
	require.NotNil(t, out.Issue)
	require.Equal(t, issue.UID, out.Issue.UID)
	require.NotEmpty(t, out.Issue.QualifiedID)
	require.ElementsMatch(t, []string{"api", "queue"}, out.Issue.Labels)
	require.NotNil(t, out.Issue.Owner)
	require.Equal(t, "alice", *out.Issue.Owner)
	require.NotNil(t, out.Issue.AssignmentExpiresOn)
	require.NotContains(t, string(raw), "run-1")
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	var retry api.ClaimNextReadyIssueResponseBody
	require.NoError(t, json.Unmarshal(raw, &retry))
	require.False(t, retry.Changed)
	require.True(t, retry.Held)
	require.Equal(t, issue.UID, retry.Issue.UID)
}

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
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "ready", Author: "tester", Labels: []string{"api", "queue"}})
	require.NoError(t, err)
	path := daemontest.ProjectPath(pid) + "/ready/actions/claim"
	headers := map[string]string{"Idempotency-Key": "run"}
	body := map[string]any{"actor": "alice", "ttl_seconds": 300, "labels": []string{"api", "queue"}, "exclude_labels": []string{"paused", "later"}}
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
	env = testenv.NewFromDB(t, filepath.Join(env.Home, "kata.db"))
	body["labels"] = []string{"queue", "api", "api"}
	body["exclude_labels"] = []string{"later", "paused", "later"}
	retry := claim()
	require.False(t, retry.Changed)
	require.Equal(t, first.Issue.AssignmentExpiresOn, retry.Issue.AssignmentExpiresOn)
	renewed, err := env.DB.ClaimOwner(t.Context(), db.ClaimOwnerParams{IssueID: issue.ID, Actor: "alice", TTL: time.Hour})
	require.NoError(t, err)
	require.Equal(t, "issue.assignment_renewed", renewed.Event.Type)
	retry = claim()
	require.True(t, retry.Held)
	require.False(t, retry.Changed)
	require.Equal(t, renewed.Issue.AssignmentExpiresOn, retry.Issue.AssignmentExpiresOn)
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
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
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
	require.NotContains(t, string(raw), "idempotency_key")
	var out api.ClaimNextReadyIssueResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	require.NotNil(t, out.Issue)
	require.Equal(t, root.UID, out.Issue.UID)
	require.NotNil(t, out.Issue.Owner)
	require.Equal(t, "worker-a", *out.Issue.Owner)
	// With the only visible issue claimed, a keyless request must leave
	// the ready issue outside the token's subtree alone.
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, map[string]string{"Authorization": "Bearer worker-token"})
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.JSONEq(t, `{"issue":null,"changed":false,"held":false}`, string(raw))
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/events?after_id=0&limit=100", nil, headers)
	require.Equal(t, 200, resp.StatusCode)
	require.Contains(t, string(raw), "issue.assigned")
	headers["Authorization"] = "Bearer coordinator-token"
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "idempotency_mismatch")
	headers["Idempotency-Key"] = "another"
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), hidden.UID)
	headers["Authorization"] = "Bearer worker-token"
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "idempotency_unavailable")
	require.NotContains(t, string(raw), hidden.UID)
}

func TestClaimNextReadyFederation(t *testing.T) {
	hub, spoke, hp, sp, issue, token := daemontest.CreateClaimForwardingPair(t, "claim,pull,push")
	body := map[string]any{"actor": "tester", "ttl_seconds": 300}
	path := daemontest.ProjectPath(hp.ID) + "/ready/actions/claim"
	// A keyless hub must not treat an enrollment bearer as a local caller.
	resp, raw := daemontest.EnvDoRaw(t, hub, http.MethodPost, path, body, map[string]string{"Authorization": "Bearer " + token})
	require.Equal(t, 403, resp.StatusCode, string(raw))
	resp, raw = daemontest.EnvDoRaw(t, hub, http.MethodPost, path, body, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), issue.UID)
	path = daemontest.ProjectPath(sp.ID) + "/ready/actions/claim"
	body["labels"] = []string{"x"}
	body["exclude_labels"] = []string{"paused"}
	resp, raw = daemontest.EnvDoRaw(t, spoke, http.MethodPost, path, body, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "federated_claim_next_unsupported")
}
