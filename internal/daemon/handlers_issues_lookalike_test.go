package daemon_test

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// lookalikeConflict posts a create and returns the candidates of its 409.
func lookalikeConflict(t *testing.T, env *testenv.Env, projectID int64, body map[string]any, headers map[string]string) []map[string]any {
	t.Helper()
	resp, raw := envDoRaw(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/issues", projectID), body, headers)
	envelope := assertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "duplicate_candidates")
	encoded, err := json.Marshal(envelope.Error.Data["candidates"])
	require.NoError(t, err)
	var candidates []map[string]any
	require.NoError(t, json.Unmarshal(encoded, &candidates))
	return candidates
}

func TestCreate_LookalikeCandidatesSortedAndEnriched(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	sameTitle, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "Fix login race", Body: "token refresh loses the cookie", Author: "agent-1",
	})
	require.NoError(t, err)
	closed, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "fix login race", Body: "Safari double-submits the callback", Author: "agent-1",
		Owner: new("agent-2"), Labels: []string{"bug"}, Metadata: map[string]jsontext.Value{"work.branch": jsontext.Value(`"login-race"`)},
	})
	require.NoError(t, err)
	_, _, _, err = env.DB.CloseIssue(t.Context(), closed.ID, "done", "agent-2", strings.Repeat("界", 200), nil)
	require.NoError(t, err)

	candidates := lookalikeConflict(t, env, project.ID, map[string]any{
		"actor": "agent-1", "title": "fix login race", "body": "Safari double-submits the callback",
	}, nil)

	require.Len(t, candidates, 2)
	assert.Equal(t, closed.ShortID, candidates[0]["short_id"], "the higher score comes first")
	assert.Equal(t, "closed", candidates[0]["status"])
	assert.Equal(t, "done", candidates[0]["closed_reason"])
	assert.Equal(t, strings.Repeat("界", 160), candidates[0]["close_message"])
	assert.Equal(t, "agent-2", candidates[0]["owner"])
	assert.Equal(t, []any{"bug"}, candidates[0]["labels"])
	assert.Equal(t, map[string]any{"work.branch": "login-race"}, candidates[0]["metadata"])
	assert.Equal(t, sameTitle.ShortID, candidates[1]["short_id"])
	assert.Equal(t, "open", candidates[1]["status"])
	assert.Equal(t, []any{}, candidates[1]["labels"])
	for _, absent := range []string{"closed_reason", "close_message", "owner", "holder"} {
		assert.NotContains(t, candidates[1], absent)
	}
}

func TestCreate_LookalikeCandidateHolder(t *testing.T) {
	hub := testenv.New(t)
	project, leased := createClaimHubIssue(t, hub)
	resp := claimPost(t, hub, project.ID, leased.ShortID, "claim", map[string]any{
		"holder": "hub-cli", "client_kind": "cli", "claim_kind": "hard",
	}, nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	candidates := lookalikeConflict(t, hub, project.ID, map[string]any{"actor": "tester", "title": leased.Title}, nil)

	require.Len(t, candidates, 1)
	assert.Equal(t, "hub-cli", candidates[0]["holder"])

	// A timed lease past its expiry that no sweep has released yet is not held.
	lapsed, _, err := hub.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "rotate signing keys", Author: "tester",
	})
	require.NoError(t, err)
	_, err = hub.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
		ProjectID: project.ID, IssueRef: lapsed.UID, ClaimKind: "timed", TTL: time.Hour,
		Principal: db.ClaimPrincipal{HolderInstanceUID: hub.DB.InstanceUID(), Holder: "hub-cli", ClientKind: "cli"},
		Now:       time.Now().UTC().Add(-2 * time.Hour),
	})
	require.NoError(t, err)

	candidates = lookalikeConflict(t, hub, project.ID, map[string]any{"actor": "tester", "title": lapsed.Title}, nil)

	require.Len(t, candidates, 1)
	assert.Equal(t, lapsed.ShortID, candidates[0]["short_id"])
	assert.NotContains(t, candidates[0], "holder")
}

// An issue-scoped token sees candidates only inside its subtree, with the
// fields a show of the same issue gives it and never the close message.
func TestCreate_LookalikeScopedTokenFields(t *testing.T) {
	env, project, source, target, _ := scopedReplyFixture(t, true)
	ctx := t.Context()
	_, err := env.DB.AddLabel(ctx, source.ID, "bug", "coordinator")
	require.NoError(t, err)
	_, err = env.DB.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: source.ID, Actor: "coordinator", Patch: map[string]jsontext.Value{
		"work.branch":     jsontext.Value(`"reply-source"`),
		"notify.d29ya2Vy": jsontext.Value(fmt.Sprintf(`{"from":"lead","message":"private","re":%q,"kind":"reply"}`, target.UID)),
	}})
	require.NoError(t, err)
	outside, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: source.Title, Author: "coordinator"})
	require.NoError(t, err)
	for _, issue := range []db.Issue{source, outside} {
		_, _, _, err = env.DB.CloseIssue(ctx, issue.ID, "done", "coordinator", "closed after the confidential review", nil)
		require.NoError(t, err)
	}
	headers := map[string]string{"Authorization": "Bearer worker-token"}

	resp, raw := envDoRaw(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/issues", project.ID), map[string]any{
		"title": source.Title, "links": []map[string]any{{"type": "parent", "to_ref": source.ShortID}},
	}, headers)

	envelope := assertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "duplicate_candidates")
	assert.NotContains(t, string(raw), "confidential")
	assert.NotContains(t, string(raw), "private")
	encoded, err := json.Marshal(envelope.Error.Data["candidates"])
	require.NoError(t, err)
	var candidates []struct {
		ShortID      string         `json:"short_id"`
		Status       string         `json:"status"`
		ClosedReason string         `json:"closed_reason"`
		Labels       []string       `json:"labels"`
		Metadata     map[string]any `json:"metadata"`
	}
	require.NoError(t, json.Unmarshal(encoded, &candidates))
	require.Len(t, candidates, 1)
	assert.Equal(t, source.ShortID, candidates[0].ShortID)
	assert.Equal(t, "closed", candidates[0].Status)
	assert.Equal(t, "done", candidates[0].ClosedReason)
	assert.Equal(t, []string{"bug"}, candidates[0].Labels)
	showResp, showRaw := envDoRaw(t, env, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%d/issues/%s", project.ID, source.ShortID), nil, headers)
	require.Equal(t, http.StatusOK, showResp.StatusCode, string(showRaw))
	var shown struct {
		Issue struct {
			Metadata map[string]any `json:"metadata"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(showRaw, &shown))
	assert.Equal(t, map[string]any{"work.branch": "reply-source"}, shown.Issue.Metadata)
	assert.Equal(t, shown.Issue.Metadata, candidates[0].Metadata)
}

func TestCreate_LookalikesReport(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	existing, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "Fix login race", Body: "Safari double-submits the callback", Author: "agent-1",
	})
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/projects/%d/issues", project.ID)
	type created struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
		Lookalikes []struct {
			ShortID    string `json:"short_id"`
			ExactTitle bool   `json:"exact_title"`
		} `json:"lookalikes"`
	}

	resp, raw := envDoRaw(t, env, http.MethodPost, path, map[string]any{
		"actor": "agent-1", "title": "fix login race", "body": "token refresh loses the cookie", "lookalikes": "report",
	}, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var reported created
	require.NoError(t, json.Unmarshal(raw, &reported))
	assert.NotEmpty(t, reported.Issue.ShortID)
	assert.NotEqual(t, existing.ShortID, reported.Issue.ShortID)
	require.Len(t, reported.Lookalikes, 1)
	assert.Equal(t, existing.ShortID, reported.Lookalikes[0].ShortID)
	assert.True(t, reported.Lookalikes[0].ExactTitle)

	resp, raw = envDoRaw(t, env, http.MethodPost, path, map[string]any{
		"actor": "agent-1", "title": "rotate signing keys", "lookalikes": "report",
	}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.NotContains(t, string(raw), `"lookalikes"`)

	resp, raw = envDoRaw(t, env, http.MethodPost, path, map[string]any{
		"actor": "agent-1", "title": "fix login race", "lookalikes": "report", "force_new": true,
	}, nil)
	envelope := assertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
	assert.Contains(t, envelope.Error.Message, "mutually exclusive")
	issues, err := env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: project.ID, Limit: 10})
	require.NoError(t, err)
	assert.Len(t, issues, 3, "the refused request must create nothing")
}
