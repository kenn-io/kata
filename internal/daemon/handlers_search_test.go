package daemon_test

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
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/testenv"
)

func TestSearchEndpoint_ReturnsHitsWithScores(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")
	createIssueViaHTTP(t, env, pid, "fix login crash on Safari")
	createIssueViaHTTP(t, env, pid, "unrelated")

	resp, bs := envGetRaw(t, env, projectPath(pid)+"/search?q="+url.QueryEscape("login Safari"))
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
			env := testenv.New(t, testenv.WithInsecureReadonly(), func(cfg *daemon.ServerConfig) {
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

			resp, bs := envGetRaw(t, env, projectPath(project.ID)+"/search?q="+url.QueryEscape("credential rotation"))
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

	env := testenv.New(t, testenv.WithInsecureReadonly(), func(cfg *daemon.ServerConfig) {
		cfg.Embedder = emb
	})
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)

	for _, mode := range []string{"semantic", "hybrid"} {
		resp, bs := envGetRaw(t, env, projectPath(project.ID)+"/search?q=anything&mode="+mode)
		assertAPIError(t, resp.StatusCode, bs, http.StatusUnauthorized, "auth_required")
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
		path := projectPath(shared.ID) + "/search?q=claim"
		resp, body := envGetRaw(t, spoke, path+"&mode=semantic")
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(body))
		resp, body = envGetRaw(t, spoke, path)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		require.Contains(t, string(body), `"mode":"lexical"`)
		require.NotContains(t, string(body), `"degraded":true`)
	})
}

func TestSearchEndpoint_EmptyQueryIsValidationError(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")

	resp, bs := envGetRaw(t, env, projectPath(pid)+"/search?q=")
	assertAPIError(t, resp.StatusCode, bs, 400, "validation")
}

func TestSearchEndpoint_UnknownProjectIs404(t *testing.T) {
	env := testenv.New(t)
	resp, bs := envGetRaw(t, env, "/api/v1/projects/9999/search?q=anything")
	assertAPIError(t, resp.StatusCode, bs, 404, "not_found")
}

// TestSearchEndpointRepeatedLabelFiltersRequireEveryLabel pins that ?label=
// is repeatable and ANDs (mirrors ListIssuesRequest/ReadyRequest semantics):
// a request with two label params must return only the issue carrying both,
// while a single label param returns every issue carrying it.
func TestSearchEndpointRepeatedLabelFiltersRequireEveryLabel(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")
	both := createIssueViaHTTP(t, env, pid, "zzzlabeltoken both bug and urgent")
	bugOnly := createIssueViaHTTP(t, env, pid, "zzzlabeltoken bug only")
	neither := createIssueViaHTTP(t, env, pid, "zzzlabeltoken plain issue")
	postLabel(t, env, pid, both, "bug")
	postLabel(t, env, pid, both, "urgent")
	postLabel(t, env, pid, bugOnly, "bug")
	_ = neither

	resp, bs := envGetRaw(t, env, projectPath(pid)+"/search?q=zzzlabeltoken&label=bug&label=urgent")
	require.Equal(t, 200, resp.StatusCode)
	body := string(bs)
	assert.Contains(t, body, `"title":"zzzlabeltoken both bug and urgent"`)
	assert.NotContains(t, body, `"title":"zzzlabeltoken bug only"`,
		"single label=bug entry lacks the urgent label required by the AND filter")
	assert.NotContains(t, body, `"title":"zzzlabeltoken plain issue"`)

	resp, bs = envGetRaw(t, env, projectPath(pid)+"/search?q=zzzlabeltoken&label=bug")
	require.Equal(t, 200, resp.StatusCode)
	body = string(bs)
	assert.Contains(t, body, `"title":"zzzlabeltoken both bug and urgent"`)
	assert.Contains(t, body, `"title":"zzzlabeltoken bug only"`,
		"a single label=bug filter should return every bug-labeled issue")
	assert.NotContains(t, body, `"title":"zzzlabeltoken plain issue"`)
}

// TestSearchEndpointExcludeLabel pins ?exclude_label= passthrough: an issue
// carrying the excluded label is omitted while an unlabeled sibling matching
// the same query token still surfaces.
func TestSearchEndpointExcludeLabel(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")
	urgent := createIssueViaHTTP(t, env, pid, "zzzexcludetoken urgent issue")
	plain := createIssueViaHTTP(t, env, pid, "zzzexcludetoken plain issue")
	postLabel(t, env, pid, urgent, "urgent")
	_ = plain

	resp, bs := envGetRaw(t, env, projectPath(pid)+"/search?q=zzzexcludetoken&exclude_label=urgent")
	require.Equal(t, 200, resp.StatusCode)
	body := string(bs)
	assert.NotContains(t, body, `"title":"zzzexcludetoken urgent issue"`)
	assert.Contains(t, body, `"title":"zzzexcludetoken plain issue"`)
}

// TestSearchEndpoint_EmptyResultsIsArrayNotNull pins the wire shape: a
// search with no matches must return "results":[] (a JSON array, possibly
// empty), not "results":null. CLI consumers iterate over the slice and a
// future regression that flipped to `var hits []SearchHit` would silently
// emit null and break clients that assume an array.
func TestSearchEndpoint_EmptyResultsIsArrayNotNull(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")

	resp, bs := envGetRaw(t, env, projectPath(pid)+"/search?q=zxqyq-no-such-token")
	require.Equal(t, 200, resp.StatusCode)
	body := string(bs)
	assert.Contains(t, body, `"results":[]`,
		"empty results must serialize as an array, not null")
	assert.NotContains(t, body, `"results":null`)
}

func TestSearchEndpointMissingKeyIsValidation(t *testing.T) {
	emb, err := embedding.New(embedding.Config{Credential: config.EmbeddingCredential{Source: "env:EXAMPLE_KEY", Reason: "no embedding API key (env EXAMPLE_KEY is unset)"}, BaseURL: "http://127.0.0.1:9", Model: "m", Dims: 2})
	require.NoError(t, err)
	env := testenv.New(t, func(cfg *daemon.ServerConfig) { cfg.Embedder = emb })
	p, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	// A configured embedder must explain the credential even before the index
	// becomes usable. The absent index otherwise looks like unconfigured search.
	for _, mode := range []string{"semantic", "hybrid"} {
		resp, bs := envGetRaw(t, env, projectPath(p.ID)+"/search?q=credential&mode="+mode)
		assertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "validation")
		assert.Contains(t, string(bs), "no embedding API key")
		assert.NotContains(t, string(bs), "internal")
	}
}

func TestSearchAllIssues(t *testing.T) {
	env := testenv.New(t)
	a := initLocalWorkspace(t, env, "proj-a")
	b := initLocalWorkspace(t, env, "proj-b")
	first := createScopedHTTPTestIssue(t, env, a, "history one", nil)
	second := createScopedHTTPTestIssue(t, env, b, "history two", nil)
	_, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: first.ID, Body: "history", Author: "tester"})
	require.NoError(t, err)
	_, err = env.DB.AddLabel(t.Context(), second.ID, "bug", "tester")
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
	envGetJSON(t, env, path, &page)
	require.Len(t, page.Results, 1)
	assert.Equal(t, "proj-a#"+first.ShortID, page.Results[0].QualifiedID)
	assert.Equal(t, "proj-a", page.Results[0].ProjectName)
	assert.NotEmpty(t, page.Results[0].Issue.ProjectUID)
	require.NotEmpty(t, page.Next)
	next := path + "&cursor=" + url.QueryEscape(page.Next)
	scope := map[string]string{"X-Kata-Project-Scope": `["` + second.ProjectUID + `"]`}
	resp, body := envDoRaw(t, env, http.MethodGet, path, nil, scope)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	assert.Contains(t, string(body), "history two")
	assert.NotContains(t, string(body), "history one")
	resp, _ = envDoRaw(t, env, http.MethodGet, next, nil, scope)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	envGetJSON(t, env, next, &page)
	require.Len(t, page.Results, 1)
	assert.Equal(t, second.ID, page.Results[0].Issue.ID)
	assert.True(t, page.Complete)
	for _, suffix := range []string{"&status=closed", "&exclude_label=bug", "&project_ids=1"} {
		resp, _ := envGetRaw(t, env, next+suffix)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	}
	for _, suffix := range []string{fmt.Sprintf("&project_ids=%d", b), "&label=bug&status=open"} {
		envGetJSON(t, env, path+suffix, &page)
		require.Len(t, page.Results, 1)
		assert.Equal(t, second.ID, page.Results[0].Issue.ID)
	}
	_, _, _, err = env.DB.SoftDeleteIssue(t.Context(), first.ID, "tester", "fixture cleanup")
	require.NoError(t, err)
	envGetJSON(t, env, path+"&exclude_label=bug", &page)
	require.Empty(t, page.Results)
	envGetJSON(t, env, path+"&include_deleted=true&exclude_label=bug", &page)
	require.Len(t, page.Results, 1)
	assert.Equal(t, first.ID, page.Results[0].Issue.ID)
}

func TestSearchAllValidation(t *testing.T) {
	env := testenv.New(t)
	for _, suffix := range []string{"", "&mode=hybrid", "&mode=semantic", "&mode=auto", "&mode=lexical&project_ids=0"} {
		resp, _ := envGetRaw(t, env, "/api/v1/search?q=history"+suffix)
		assert.Contains(t, []int{http.StatusBadRequest, http.StatusUnprocessableEntity}, resp.StatusCode, suffix)
	}
	for _, tc := range []struct{ suffix, message string }{
		{"&project_ids=", "project_ids must contain positive integers"},
		{"&status=", "status must be open or closed"},
		{"&project_id=123", "project_id is unsupported; use project_ids"},
		{"&project_id=", "project_id is unsupported; use project_ids"},
	} {
		t.Run(tc.suffix, func(t *testing.T) {
			resp, body := envGetRaw(t, env, "/api/v1/search?q=history&mode=lexical"+tc.suffix)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
			assert.Contains(t, string(body), tc.message)
		})
	}
}

func TestSearchAllArchivedProjectFilter(t *testing.T) {
	env := testenv.New(t)
	archived := initLocalWorkspace(t, env, "archived-project")
	active := initLocalWorkspace(t, env, "active-project")
	createScopedHTTPTestIssue(t, env, archived, "history archived", nil)
	createScopedHTTPTestIssue(t, env, active, "history active", nil)
	_, _, err := env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: archived, Actor: "tester", Force: true})
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/search?q=history&mode=lexical&include_deleted=true&project_ids=%d", archived)
	resp, body := envGetRaw(t, env, path)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	assert.NotContains(t, string(body), "history archived")
	assert.NotContains(t, string(body), "history active")
	assert.NotContains(t, string(body), "active-project")
}
