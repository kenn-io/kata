package issueapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/testenv"
)

func TestSearchEndpoint_ReturnsHitsWithScores(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	daemontest.CreateIssueViaHTTP(t, env, pid, "fix login crash on Safari")
	daemontest.CreateIssueViaHTTP(t, env, pid, "unrelated")

	resp, bs := daemontest.EnvGetRaw(t, env, daemontest.ProjectPath(pid)+"/search?q="+url.QueryEscape("login Safari"))
	require.Equal(t, 200, resp.StatusCode)
	body := string(bs)
	assert.Contains(t, body, `"query":"login Safari"`)
	assert.Contains(t, body, `"title":"fix login crash on Safari"`)
	assert.Contains(t, body, `"matched_in"`)
	assert.NotContains(t, body, `"degraded"`,
		"baseline lexical responses omit optional degradation fields")
	assert.NotContains(t, body, `"title":"unrelated"`,
		"unrelated issue should not appear in results")
}

func TestSearchEndpoint_DownloadingModel(t *testing.T) {
	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.CurrentSearch = func() httpd.SearchState { return httpd.SearchState{Downloading: true} }
	})
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	daemontest.CreateIssueViaHTTP(t, env, pid, "fix login crash")

	resp, body := daemontest.EnvGetRaw(t, env, daemontest.ProjectPath(pid)+"/search?q=login&mode=hybrid")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Contains(t, string(body), "fix login crash")
	require.Contains(t, string(body), "downloading the local search model")
	require.Equal(t, "true", resp.Header.Get("X-Kata-Embeddings-Configured"))
}

func TestSearchEndpoint_EmbeddingConfigurationHeaderAndReadonlyLexicalSearch(t *testing.T) {
	var embeddingCalls atomic.Int32
	embedderSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		embeddingCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"embedding": []float32{1, 0}}}})
	}))
	defer embedderSrv.Close()
	emb, err := embedding.New(embedding.Config{BaseURL: embedderSrv.URL, Model: "m", Dims: 2})
	require.NoError(t, err)

	for _, tc := range []struct {
		name, header string
		embedder     *embedding.Client
	}{
		{"off", "false", nil},
		{"configured", "true", emb},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t, testenv.WithInsecureReadonly(), func(cfg *httpd.Config) {
				cfg.Embedder = tc.embedder
			})
			ctx := t.Context()
			project, err := env.DB.CreateProject(ctx, "spoke-project")
			require.NoError(t, err)
			_, _, err = env.DB.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID,
				Title:     "index credential rotation",
				Body:      "keep provider calls behind daemon credentials",
				Author:    "agent",
			})
			require.NoError(t, err)

			resp, bs := daemontest.EnvGetRaw(t, env, daemontest.ProjectPath(project.ID)+"/search?q="+url.QueryEscape("credential rotation"))
			require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))
			require.Equal(t, tc.header, resp.Header.Get("X-Kata-Embeddings-Configured"))
			if tc.embedder != nil {
				assert.Contains(t, string(bs), `"mode":"lexical"`)
				assert.Equal(t, int32(0), embeddingCalls.Load(), "unauthenticated read-only search must not call embedding provider")
			}
		})
	}
}

func TestSearchEndpoint_InsecureReadonlyUnauthenticatedExplicitVectorModesRequireAuth(t *testing.T) {
	var embeddingCalls atomic.Int32
	embedderSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		embeddingCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"embedding": []float32{1, 0}}}})
	}))
	defer embedderSrv.Close()
	emb, err := embedding.New(embedding.Config{BaseURL: embedderSrv.URL, Model: "m", Dims: 2})
	require.NoError(t, err)

	env := testenv.New(t, testenv.WithInsecureReadonly(), func(cfg *httpd.Config) {
		cfg.Embedder = emb
	})
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)

	for _, mode := range []string{"semantic", "hybrid"} {
		resp, bs := daemontest.EnvGetRaw(t, env, daemontest.ProjectPath(project.ID)+"/search?q=anything&mode="+mode)
		daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusUnauthorized, "auth_required")
	}
	assert.Equal(t, int32(0), embeddingCalls.Load(), "rejected semantic search must not call embedding provider")
	t.Run("direct spoke without embedder", func(t *testing.T) {
		spoke := testenv.New(t, testenv.WithInsecureReadonly())
		shared, err := spoke.DB.CreateProject(t.Context(), "shared-project")
		require.NoError(t, err)
		_, _, err = spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: shared.ID, Title: "claim target", Author: "tester"})
		require.NoError(t, err)
		_, err = spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: shared.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: shared.UID, Enabled: true})
		require.NoError(t, err)
		path := daemontest.ProjectPath(shared.ID) + "/search?q=claim"
		resp, body := daemontest.EnvGetRaw(t, spoke, path+"&mode=semantic")
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(body))
		resp, body = daemontest.EnvGetRaw(t, spoke, path)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		require.Contains(t, string(body), `"mode":"lexical"`)
		require.NotContains(t, string(body), `"degraded":true`)
	})
}

func TestSearchEndpoint_EmptyQueryIsValidationError(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")

	resp, bs := daemontest.EnvGetRaw(t, env, daemontest.ProjectPath(pid)+"/search?q=")
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 400, "validation")
}

func TestSearchEndpoint_UnknownProjectIs404(t *testing.T) {
	env := testenv.New(t)
	resp, bs := daemontest.EnvGetRaw(t, env, "/api/v1/projects/9999/search?q=anything")
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 404, "not_found")
}

// TestSearchEndpointRepeatedLabelFiltersRequireEveryLabel pins that ?label=
// is repeatable and ANDs (mirrors ListIssuesRequest/ReadyRequest semantics):
// a request with two label params must return only the issue carrying both,
// while a single label param returns every issue carrying it.
func TestSearchEndpointRepeatedLabelFiltersRequireEveryLabel(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	both := daemontest.CreateIssueViaHTTP(t, env, pid, "zzzlabeltoken both bug and urgent")
	bugOnly := daemontest.CreateIssueViaHTTP(t, env, pid, "zzzlabeltoken bug only")
	neither := daemontest.CreateIssueViaHTTP(t, env, pid, "zzzlabeltoken plain issue")
	daemontest.PostLabel(t, env, pid, both, "bug")
	daemontest.PostLabel(t, env, pid, both, "urgent")
	daemontest.PostLabel(t, env, pid, bugOnly, "bug")
	_ = neither

	resp, bs := daemontest.EnvGetRaw(t, env, daemontest.ProjectPath(pid)+"/search?q=zzzlabeltoken&label=bug&label=urgent")
	require.Equal(t, 200, resp.StatusCode)
	body := string(bs)
	assert.Contains(t, body, `"title":"zzzlabeltoken both bug and urgent"`)
	assert.NotContains(t, body, `"title":"zzzlabeltoken bug only"`,
		"single label=bug entry lacks the urgent label required by the AND filter")
	assert.NotContains(t, body, `"title":"zzzlabeltoken plain issue"`)

	resp, bs = daemontest.EnvGetRaw(t, env, daemontest.ProjectPath(pid)+"/search?q=zzzlabeltoken&label=bug")
	require.Equal(t, 200, resp.StatusCode)
	body = string(bs)
	assert.Contains(t, body, `"title":"zzzlabeltoken both bug and urgent"`)
	assert.Contains(t, body, `"title":"zzzlabeltoken bug only"`,
		"a single label=bug filter should return every bug-labeled issue")
	assert.NotContains(t, body, `"title":"zzzlabeltoken plain issue"`)
}

// An issue that carries any excluded label is left out, not only one that
// carries them all. Rows name an issue by its short ID, never by a number.
func TestSearchEndpointExcludeLabel(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.MakeProject(t, env, "", "example-project")
	plain := daemontest.MakeIssue(t, env, pid, "zzzexcludetoken plain issue")
	for _, label := range []string{"urgent", "parked"} {
		issue := daemontest.CreateIssueViaHTTP(t, env, pid, "zzzexcludetoken "+label+" issue")
		daemontest.PostLabel(t, env, pid, issue, label)
	}

	for query, want := range map[string][]string{
		"&exclude_label=urgent":                      {"zzzexcludetoken plain issue", "zzzexcludetoken parked issue"},
		"&exclude_label=urgent&exclude_label=parked": {"zzzexcludetoken plain issue"},
	} {
		var out struct {
			Results []struct {
				Issue map[string]any `json:"issue"`
			} `json:"results"`
		}
		daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(pid)+"/search?q=zzzexcludetoken"+query, &out)
		var titles []string
		for _, hit := range out.Results {
			titles = append(titles, hit.Issue["title"].(string))
			assert.NotContains(t, hit.Issue, "number")
			if hit.Issue["title"] == plain.Title {
				assert.Equal(t, plain.ShortID, hit.Issue["short_id"])
			}
		}
		assert.ElementsMatch(t, want, titles, query)
	}
}

// TestSearchEndpoint_EmptyResultsIsArrayNotNull pins the wire shape: a
// search with no matches must return "results":[] (a JSON array, possibly
// empty), not "results":null. CLI consumers iterate over the slice and a
// future regression that flipped to `var hits []SearchHit` would silently
// emit null and break clients that assume an array.
func TestSearchEndpoint_EmptyResultsIsArrayNotNull(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")

	resp, bs := daemontest.EnvGetRaw(t, env, daemontest.ProjectPath(pid)+"/search?q=zxqyq-no-such-token")
	require.Equal(t, 200, resp.StatusCode)
	body := string(bs)
	assert.Contains(t, body, `"results":[]`,
		"empty results must serialize as an array, not null")
	assert.NotContains(t, body, `"results":null`)
}

func TestSearchEndpointMissingKeyIsValidation(t *testing.T) {
	emb, err := embedding.New(embedding.Config{Credential: config.EmbeddingCredential{Source: "env:EXAMPLE_KEY", Reason: "no embedding API key (env EXAMPLE_KEY is unset)"}, BaseURL: "http://127.0.0.1:9", Model: "m", Dims: 2})
	require.NoError(t, err)
	env := testenv.New(t, func(cfg *httpd.Config) { cfg.Embedder = emb })
	p, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	// A configured embedder must explain the credential even before the index
	// becomes usable. The absent index otherwise looks like unconfigured search.
	for _, mode := range []string{"semantic", "hybrid"} {
		resp, bs := daemontest.EnvGetRaw(t, env, daemontest.ProjectPath(p.ID)+"/search?q=credential&mode="+mode)
		daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "validation")
		assert.Contains(t, string(bs), "no embedding API key")
		assert.NotContains(t, string(bs), "internal")
	}
}

func TestSearchAllIssues(t *testing.T) {
	env := testenv.New(t)
	a := daemontest.InitLocalWorkspace(t, env, "proj-a")
	b := daemontest.InitLocalWorkspace(t, env, "proj-b")
	first := daemontest.MakeIssue(t, env, a, "history one")
	second := daemontest.MakeIssue(t, env, b, "history two")
	_, err := env.DB.AddLabel(t.Context(), second.ID, "bug", "tester")
	require.NoError(t, err)
	const path = "/api/v1/search?q=history&mode=lexical&limit=1"
	type hit struct {
		Issue       db.Issue `json:"issue"`
		ProjectName string   `json:"project_name"`
		QualifiedID string   `json:"qualified_id"`
	}
	var page struct {
		Results  []hit  `json:"results"`
		Next     string `json:"next_cursor"`
		Complete bool   `json:"complete"`
	}
	daemontest.EnvGetJSON(t, env, path, &page)
	require.Len(t, page.Results, 1)
	assert.Equal(t, "proj-a#"+first.ShortID, page.Results[0].QualifiedID)
	assert.Equal(t, "proj-a", page.Results[0].ProjectName)
	assert.NotEmpty(t, page.Results[0].Issue.ProjectUID)
	require.NotEmpty(t, page.Next)
	next := path + "&cursor=" + url.QueryEscape(page.Next)
	scope := map[string]string{"X-Kata-Project-Scope": `["` + second.ProjectUID + `"]`}
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, scope)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	assert.Contains(t, string(body), "history two")
	assert.NotContains(t, string(body), "history one")
	resp, _ = daemontest.EnvDoRaw(t, env, http.MethodGet, next, nil, scope)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	daemontest.EnvGetJSON(t, env, next, &page)
	require.Len(t, page.Results, 1)
	assert.Equal(t, second.ID, page.Results[0].Issue.ID)
	assert.True(t, page.Complete)
	for _, suffix := range []string{"&status=closed", "&exclude_label=bug", "&project_ids=1"} {
		resp, _ := daemontest.EnvGetRaw(t, env, next+suffix)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	}
	for _, suffix := range []string{fmt.Sprintf("&project_ids=%d", b), "&label=bug&status=open"} {
		daemontest.EnvGetJSON(t, env, path+suffix, &page)
		require.Len(t, page.Results, 1)
		assert.Equal(t, second.ID, page.Results[0].Issue.ID)
	}
	_, _, _, err = env.DB.SoftDeleteIssue(t.Context(), first.ID, "tester", "fixture cleanup")
	require.NoError(t, err)
	daemontest.EnvGetJSON(t, env, path+"&exclude_label=bug", &page)
	require.Empty(t, page.Results)
	daemontest.EnvGetJSON(t, env, path+"&include_deleted=true&exclude_label=bug", &page)
	require.Len(t, page.Results, 1)
	assert.Equal(t, first.ID, page.Results[0].Issue.ID)
}

func TestSearchAllMatchingComment(t *testing.T) {
	env := testenv.New(t)
	for _, name := range []string{"proj-a", "proj-b"} {
		issue := daemontest.MakeIssue(t, env, daemontest.InitLocalWorkspace(t, env, name), "packing list")
		_, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "zephyr crates for " + name})
		require.NoError(t, err)
	}
	var page struct {
		Results []api.SearchHit `json:"results"`
	}
	daemontest.EnvGetJSON(t, env, "/api/v1/search?q=zephyr&mode=lexical", &page)
	require.Len(t, page.Results, 2)
	for i, name := range []string{"proj-a", "proj-b"} {
		require.NotNil(t, page.Results[i].MatchedComment)
		assert.Regexp(t, "^c:[a-z0-9]{6,26}$", page.Results[i].MatchedComment.Handle)
		assert.Equal(t, "zephyr crates for "+name, page.Results[i].MatchedComment.Excerpt)
	}
}

func TestSearchAllValidation(t *testing.T) {
	env := testenv.New(t)
	visible := daemontest.InitLocalWorkspace(t, env, "visible-project")
	for _, suffix := range []string{"", "&mode=hybrid", "&mode=semantic", "&mode=auto"} {
		resp, body := daemontest.EnvGetRaw(t, env, "/api/v1/search?q=history"+suffix)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, suffix)
		assert.Contains(t, string(body), "mode", suffix)
	}
	for _, tc := range []struct{ suffix, message string }{
		{"&project_ids=", "project_ids must contain positive integers"},
		{"&status=", "status must be open or closed"},
		{"&project_id=", "project_id is unsupported; use project_ids"},
		{fmt.Sprintf("&project_id=%d", visible), "project_id is unsupported; use project_ids"},
	} {
		t.Run(tc.suffix, func(t *testing.T) {
			resp, body := daemontest.EnvGetRaw(t, env, "/api/v1/search?q=history&mode=lexical"+tc.suffix)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
			assert.Contains(t, string(body), tc.message)
		})
	}
}

func TestSearchEndpoint_IncludesBlockedState(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")

	blockerID := daemontest.CreateIssueViaHTTP(t, env, pid, "Prepare artifact release")
	blockedID := daemontest.CreateIssueViaHTTP(t, env, pid, "Publish artifact zzzblocked")
	readyID := daemontest.CreateIssueViaHTTP(t, env, pid, "Verify artifact zzzblocked")
	_, err := env.DB.CreateLink(t.Context(), db.CreateLinkParams{
		FromIssueID: blockerID,
		ToIssueID:   blockedID,
		Type:        "blocks",
		Author:      "alice",
	})
	require.NoError(t, err)

	var out struct {
		Results []struct {
			Issue struct {
				ID int64 `json:"id"`
			} `json:"issue"`
			Blocked bool `json:"blocked"`
		} `json:"results"`
	}
	paths := []string{daemontest.ProjectPath(pid) + "/search?q=zzzblocked", "/api/v1/search?q=zzzblocked&mode=lexical"}
	for _, path := range paths {
		out.Results = nil
		daemontest.EnvGetJSON(t, env, path, &out)
		byID := map[int64]bool{}
		for _, hit := range out.Results {
			byID[hit.Issue.ID] = hit.Blocked
		}
		assert.Equal(t, map[int64]bool{blockedID: true, readyID: false}, byID, path)
	}

	_, _, _, err = env.DB.CloseIssue(t.Context(), blockerID, "done", "alice", "", nil)
	require.NoError(t, err)
	for _, path := range paths {
		out.Results = nil
		daemontest.EnvGetJSON(t, env, path, &out)
		assert.Len(t, out.Results, 2, path)
		for _, hit := range out.Results {
			assert.False(t, hit.Blocked, "search hit %d should be unblocked after blocker closes", hit.Issue.ID)
		}
	}
}
