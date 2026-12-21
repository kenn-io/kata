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
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// lookalikeConflict posts a create and returns the candidates of its 409.
func lookalikeConflict(t *testing.T, env *testenv.Env, projectID int64, body map[string]any) []map[string]any {
	t.Helper()
	resp, raw := envDoRaw(t, env, http.MethodPost, issuesURL(projectID), body, nil)
	return conflictCandidates(t, resp.StatusCode, raw)
}

func conflictCandidates(t *testing.T, status int, raw []byte) []map[string]any {
	t.Helper()
	envelope := assertAPIError(t, status, raw, http.StatusConflict, "duplicate_candidates")
	encoded, err := json.Marshal(envelope.Error.Data["candidates"])
	require.NoError(t, err)
	var candidates []map[string]any
	require.NoError(t, json.Unmarshal(encoded, &candidates))
	switch len(candidates) {
	case 1:
		assert.Equal(t, "1 existing issue matches this title", envelope.Error.Message)
	case 2:
		assert.Equal(t, "2 existing issues match this title", envelope.Error.Message)
	}
	return candidates
}

func TestCreate_LookalikeCandidatesSortedAndEnriched(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "example-project")
	sameTitle := mkIssue(t, env, pid, "Fix login race")
	closed, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid, Title: "fix login race", Body: "Safari double-submits the callback", Author: "agent-1",
		Owner: new("agent-2"), Labels: []string{"bug"}, Metadata: map[string]jsontext.Value{"work.branch": jsontext.Value(`"login-race"`)},
	})
	require.NoError(t, err)
	_, _, _, err = env.DB.CloseIssue(t.Context(), closed.ID, "done", "agent-2", strings.Repeat("界", 200), nil)
	require.NoError(t, err)

	candidates := lookalikeConflict(t, env, pid, map[string]any{
		"actor": "agent-1", "title": "fix login race", "body": "Safari double-submits the callback",
	})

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
	// Both closed issues still count toward the plural conflict message.
	_, _, _, err = env.DB.CloseIssue(t.Context(), sameTitle.ID, "done", "agent-1", "fixed", nil)
	require.NoError(t, err)
	require.Len(t, lookalikeConflict(t, env, pid, map[string]any{"actor": "agent-1", "title": closed.Title}), 2)
}

func TestCreate_LookalikeCandidateHolder(t *testing.T) {
	hub := testenv.New(t)
	project, leased := createClaimHubIssue(t, hub)
	resp := claimPost(t, hub, project.ID, leased.ShortID, "claim", map[string]any{
		"holder": "hub-cli", "client_kind": "cli", "claim_kind": "hard",
	}, nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	candidates := lookalikeConflict(t, hub, project.ID, map[string]any{"actor": "tester", "title": leased.Title})

	require.Len(t, candidates, 1)
	assert.Equal(t, "hub-cli", candidates[0]["holder"])

	// A timed lease past its expiry that no sweep has released yet is not held.
	lapsed := mkIssue(t, hub, project.ID, "rotate signing keys")
	_, err := hub.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
		ProjectID: project.ID, IssueRef: lapsed.UID, ClaimKind: "timed", TTL: time.Hour,
		Principal: db.ClaimPrincipal{HolderInstanceUID: hub.DB.InstanceUID(), Holder: "hub-cli", ClientKind: "cli"},
		Now:       time.Now().UTC().Add(-2 * time.Hour),
	})
	require.NoError(t, err)

	candidates = lookalikeConflict(t, hub, project.ID, map[string]any{"actor": "tester", "title": lapsed.Title})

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
	outside := mkIssue(t, env, project.ID, source.Title)
	for _, issue := range []db.Issue{source, outside} {
		_, _, _, err = env.DB.CloseIssue(ctx, issue.ID, "done", "coordinator", "closed after the confidential review", nil)
		require.NoError(t, err)
	}
	headers := map[string]string{"Authorization": "Bearer worker-token"}

	resp, raw := envDoRaw(t, env, http.MethodPost, issuesURL(project.ID), map[string]any{
		"title": source.Title, "links": []map[string]any{{"type": "parent", "to_ref": source.ShortID}},
	}, headers)

	candidates := conflictCandidates(t, resp.StatusCode, raw)
	assert.NotContains(t, string(raw), "confidential")
	assert.NotContains(t, string(raw), "private")
	require.Len(t, candidates, 1)
	assert.Equal(t, source.ShortID, candidates[0]["short_id"])
	assert.Equal(t, "closed", candidates[0]["status"])
	assert.Equal(t, "done", candidates[0]["closed_reason"])
	assert.Equal(t, []any{"bug"}, candidates[0]["labels"])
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
	assert.Equal(t, shown.Issue.Metadata, candidates[0]["metadata"])
}

func TestCreate_LookalikesReport(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "example-project")
	path := issuesURL(pid)
	resp, raw := envDoRaw(t, env, http.MethodPost, path, map[string]any{
		"actor": "agent-1", "title": "Fix login race", "body": "Safari double-submits the callback", "lookalikes": "report",
	}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.NotContains(t, string(raw), `"lookalikes"`)
	existing := issueShortIDFromCreate(t, raw)

	var reported api.MutationResponse
	envPostJSON(t, env, path, map[string]any{
		"actor": "agent-1", "title": "fix login race", "body": "token refresh loses the cookie", "lookalikes": "report",
	}, &reported.Body)
	assert.NotEmpty(t, reported.Body.Issue.ShortID)
	assert.NotEqual(t, existing, reported.Body.Issue.ShortID)
	require.Len(t, reported.Body.Lookalikes, 1)
	assert.Equal(t, existing, reported.Body.Lookalikes[0].ShortID)
	assert.True(t, reported.Body.Lookalikes[0].ExactTitle)

	resp, raw = envDoRaw(t, env, http.MethodPost, path, map[string]any{
		"actor": "agent-1", "title": "fix login race", "lookalikes": "report", "force_new": true,
	}, nil)
	envelope := assertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
	assert.Contains(t, envelope.Error.Message, "mutually exclusive")
	issues, err := env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: pid, Limit: 10})
	require.NoError(t, err)
	assert.Len(t, issues, 2, "the refused request must create nothing")
}

func TestCreate_LookalikeDistinctTitlesNotRefusedAndCJKStillCaught(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "example-project")
	path := issuesURL(pid)

	distinctPairs := [][2]string{
		{"Release widget 1.2.1", "Release widget 1.2.2"},
		{"Weekly report 2026-11-12", "Weekly report 2026-12-11"},
		{"Serve docs over HTTP", "Serve docs over HTTPS"},
		{"Upgrade postgres 17 to 18", "Upgrade postgres 18 to 17"},
		{"Merge hub into spoke", "Merge spoke into hub"},
		{"Port parser to C", "Port parser to C++"},
		{"Migrate issues to hub", "Migrate issues from hub"},
	}
	for i, pair := range distinctPairs {
		resp, raw := envDoRaw(t, env, http.MethodPost, path, map[string]any{
			"actor": "agent-1", "title": pair[0], "body": fmt.Sprintf("unique first body %d alpha", i),
		}, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, "seed %q: %s", pair[0], raw)
		resp, raw = envDoRaw(t, env, http.MethodPost, path, map[string]any{
			"actor": "agent-1", "title": pair[1], "body": fmt.Sprintf("different second body %d omega", i),
		}, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, "distinct pair %q -> %q must not conflict: %s", pair[0], pair[1], raw)
	}

	// Verify lookalike_body=ignore also allows every distinct pair.
	pidIgnore := mkProject(t, env, "", "ignore-project")
	for _, pair := range distinctPairs {
		resp, raw := envDoRaw(t, env, http.MethodPost, issuesURL(pidIgnore), map[string]any{
			"actor": "agent-1", "title": pair[0], "body": "boilerplate body", "lookalike_body": "ignore",
		}, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, "seed ignore %q: %s", pair[0], raw)
		resp, raw = envDoRaw(t, env, http.MethodPost, issuesURL(pidIgnore), map[string]any{
			"actor": "agent-1", "title": pair[1], "body": "boilerplate body", "lookalike_body": "ignore",
		}, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, "ignore distinct %q -> %q must not conflict: %s", pair[0], pair[1], raw)
	}

	// Identical unspaced CJK titles with empty bodies still conflict (no #974 regression).
	pidCJK := mkProject(t, env, "", "cjk-project")
	resp, raw := envDoRaw(t, env, http.MethodPost, issuesURL(pidCJK), map[string]any{
		"actor": "agent-1", "title": "修复登录页面崩溃",
	}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	candidates := lookalikeConflict(t, env, pidCJK, map[string]any{
		"actor": "agent-1", "title": "修复登录页面崩溃",
	})
	require.Len(t, candidates, 1)
}
