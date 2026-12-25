package issueapi_test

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
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// lookalikeConflict posts a create and returns the candidates of its 409.
func lookalikeConflict(t *testing.T, env *testenv.Env, projectID int64, body map[string]any) []map[string]any {
	t.Helper()
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuesURL(projectID), body, nil)
	return conflictCandidates(t, resp.StatusCode, raw)
}

func conflictCandidates(t *testing.T, status int, raw []byte) []map[string]any {
	t.Helper()
	envelope := daemontest.AssertAPIError(t, status, raw, http.StatusConflict, "duplicate_candidates")
	assert.Equal(t, "comment on an existing issue, or pass --force-new to create anyway", envelope.Error.Hint)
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
	pid := daemontest.MakeProject(t, env, "", "example-project")
	sameTitle := daemontest.MakeIssue(t, env, pid, "Fix login race")
	closed, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid, Title: "fix login race", Body: "Safari double-submits the callback", Author: "agent-1",
		Owner: new("agent-2"), Labels: []string{"bug"}, Metadata: map[string]jsontext.Value{"work.branch": jsontext.Value(`"login-race"`)},
	})
	require.NoError(t, err)
	_, _, _, err = env.DB.CloseIssue(t.Context(), closed.ID, "done", "agent-2", "a"+strings.Repeat("e\u0301", 100), nil)
	require.NoError(t, err)

	candidates := lookalikeConflict(t, env, pid, map[string]any{
		"actor": "agent-1", "title": "fix login race", "body": "Safari double-submits the callback",
	})

	require.Len(t, candidates, 2)
	assert.Equal(t, closed.ShortID, candidates[0]["short_id"], "the higher score comes first")
	assert.Equal(t, "closed", candidates[0]["status"])
	assert.Equal(t, "done", candidates[0]["closed_reason"])
	assert.Equal(t, "a"+strings.Repeat("e\u0301", 79), candidates[0]["close_message"])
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
	project, leased := daemontest.CreateClaimHubIssue(t, hub)
	resp := daemontest.ClaimPost(t, hub, project.ID, leased.ShortID, "claim", map[string]any{
		"holder": "hub-cli", "client_kind": "cli", "claim_kind": "hard",
	}, nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	candidates := lookalikeConflict(t, hub, project.ID, map[string]any{"actor": "tester", "title": leased.Title})

	require.Len(t, candidates, 1)
	assert.Equal(t, "hub-cli", candidates[0]["holder"])

	// A timed lease past its expiry that no sweep has released yet is not held.
	lapsed := daemontest.MakeIssue(t, hub, project.ID, "rotate signing keys")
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
	env, project, source, target, _ := daemontest.ScopedReplyFixture(t, true)
	ctx := t.Context()
	_, err := env.DB.AddLabel(ctx, source.ID, "bug", "coordinator")
	require.NoError(t, err)
	_, err = env.DB.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: source.ID, Actor: "coordinator", Patch: map[string]jsontext.Value{
		"work.branch":     jsontext.Value(`"reply-source"`),
		"notify.d29ya2Vy": jsontext.Value(fmt.Sprintf(`{"from":"lead","message":"private","re":%q,"kind":"reply"}`, target.UID)),
	}})
	require.NoError(t, err)
	outside := daemontest.MakeIssue(t, env, project.ID, source.Title)
	for _, issue := range []db.Issue{source, outside} {
		_, _, _, err = env.DB.CloseIssue(ctx, issue.ID, "done", "coordinator", "closed after the confidential review", nil)
		require.NoError(t, err)
	}
	headers := map[string]string{"Authorization": "Bearer worker-token"}

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuesURL(project.ID), map[string]any{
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
	showResp, showRaw := daemontest.EnvDoRaw(t, env, http.MethodGet,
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
	pid := daemontest.MakeProject(t, env, "", "example-project")
	path := daemontest.IssuesURL(pid)
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{
		"actor": "agent-1", "title": "Fix login race", "body": "Safari double-submits the callback", "lookalikes": "report",
	}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.NotContains(t, string(raw), `"lookalikes"`)
	existing := daemontest.IssueShortIDFromCreate(t, raw)

	var reported api.MutationResponse
	daemontest.EnvPostJSON(t, env, path, map[string]any{
		"actor": "agent-1", "title": "fix login race", "body": "token refresh loses the cookie", "lookalikes": "report",
	}, &reported.Body)
	assert.NotEmpty(t, reported.Body.Issue.ShortID)
	assert.NotEqual(t, existing, reported.Body.Issue.ShortID)
	require.Len(t, reported.Body.Lookalikes, 1)
	assert.Equal(t, existing, reported.Body.Lookalikes[0].ShortID)
	assert.True(t, reported.Body.Lookalikes[0].ExactTitle)

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{
		"actor": "agent-1", "title": "fix login race", "lookalikes": "report", "force_new": true,
	}, nil)
	envelope := daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
	assert.Contains(t, envelope.Error.Message, "mutually exclusive")
	issues, err := env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: pid, Limit: 10})
	require.NoError(t, err)
	assert.Len(t, issues, 2, "the refused request must create nothing")
}

// Recurring work reuses a finished issue's title, and the web UI and TUI cannot
// override a refusal, so a closed issue needs similar text to refuse a create.
func TestCreate_ClosedSameTitleReportsWithoutRefusing(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.MakeProject(t, env, "", "example-project")
	path := daemontest.IssuesURL(pid)
	create := func(body, lookalikes string) (*http.Response, []byte) {
		return daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{
			"actor": "agent-1", "title": "Weekly report", "body": body, "lookalikes": lookalikes,
		}, nil)
	}
	resp, raw := create("numbers for the first week", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	closed := daemontest.IssueShortIDFromCreate(t, raw)
	issue, err := env.DB.IssueByShortID(t.Context(), pid, closed, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, _, _, err = env.DB.CloseIssue(t.Context(), issue.ID, "done", "agent-1", "sent", nil)
	require.NoError(t, err)

	resp, raw = create("numbers for the first week", "")
	require.Len(t, conflictCandidates(t, resp.StatusCode, raw), 1, "similar text still refuses")

	resp, raw = create("incident summary", "report")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var reported api.MutationResponse
	require.NoError(t, json.Unmarshal(raw, &reported.Body))
	require.Len(t, reported.Body.Lookalikes, 1)
	assert.Equal(t, closed, reported.Body.Lookalikes[0].ShortID)
	_, _, _, err = env.DB.CloseIssue(t.Context(), reported.Body.Issue.ID, "done", "agent-1", "sent", nil)
	require.NoError(t, err)

	resp, raw = create("staffing changes", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.NotContains(t, string(raw), `"lookalikes"`)

	resp, raw = create("budget questions", "")
	assert.Len(t, conflictCandidates(t, resp.StatusCode, raw), 3, "the open issue refuses, and the list includes the closed ones")
}

func TestCreate_LookalikeDistinctTitles(t *testing.T) {
	env := testenv.New(t)
	defaultPath := daemontest.IssuesURL(daemontest.MakeProject(t, env, "", "example-project"))
	ignorePath := daemontest.IssuesURL(daemontest.MakeProject(t, env, "", "ignore-project"))
	bodies := [2]string{"alpha", "omega"}
	distinctPairs := [][2]string{
		{"Release widget 1.2.1", "Release widget 1.2.2"},
		{"Weekly report 2026-11-12", "Weekly report 2026-12-11"},
		{"Serve docs over HTTP", "Serve docs over HTTPS"},
		{"Upgrade postgres 17 to 18", "Upgrade postgres 18 to 17"},
		{"Merge hub into spoke", "Merge spoke into hub"},
		{"Port parser to C", "Port parser to C++"},
		{"Migrate issues to hub", "Migrate issues from hub"},
	}
	for _, pair := range distinctPairs {
		t.Run(pair[0], func(t *testing.T) {
			for i, title := range pair {
				daemontest.EnvPostJSON(t, env, defaultPath, map[string]any{
					"actor": "agent-1", "title": title, "body": bodies[i],
				}, nil)
				daemontest.EnvPostJSON(t, env, ignorePath, map[string]any{
					"actor": "agent-1", "title": title, "body": "boilerplate body", "lookalike_body": "ignore",
				}, nil)
			}
		})
	}
}
