package federationapi_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/search"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
	"go.kenn.io/kata/internal/vector"
)

func TestDirectSpokeSearchUsesHubResults(t *testing.T) {
	spoke, replica, issue, unpulled := daemontest.NewDirectSpokeSearchFixture(t)
	resp, raw := daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=concept&mode=semantic", replica.ID))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var body struct {
		api.PageMetadata
		Results []struct {
			Issue  db.Issue `json:"issue"`
			WebURL string   `json:"web_url"`
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	require.True(t, body.Complete)
	require.False(t, body.Truncated)
	require.Len(t, body.Results, 2)
	seen := make(map[string]bool)
	for _, hit := range body.Results {
		seen[hit.Issue.UID] = true
		switch hit.Issue.UID {
		case unpulled.UID:
			require.Equal(t, unpulled.UID, hit.Issue.ShortID)
			require.Equal(t, "https://tasks.example/kata?issue="+unpulled.UID+"#direct=1", hit.WebURL)
		case issue.UID:
			require.Equal(t, "https://spoke.example/kata?issue="+issue.UID+"#direct=1", hit.WebURL)
		}
	}
	require.True(t, seen[issue.UID])
	require.True(t, seen[unpulled.UID])
	resp, raw = daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=concept&mode=semantic&status=closed", replica.ID))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.NoError(t, json.Unmarshal(raw, &body))
	require.Empty(t, body.Results)
	require.True(t, body.Complete)
	require.False(t, body.Truncated)

	resp, raw = daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=concept&mode=semantic&limit=1", replica.ID))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.NoError(t, json.Unmarshal(raw, &body))
	require.Len(t, body.Results, 1)
	require.False(t, body.Complete)
	require.True(t, body.Truncated)
}

func TestDirectSpokeSearchCompleteness(t *testing.T) {
	spoke, replica, issue, _ := daemontest.NewDirectSpokeSearchFixture(t)
	check := func(query string, complete bool) {
		t.Helper()
		resp, raw := daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=concept&%s", replica.ID, query))
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		var body api.SearchResponse
		require.NoError(t, json.Unmarshal(raw, &body.Body))
		assert.Equal(t, complete, body.Body.Complete, query)
		assert.Equal(t, !complete, body.Body.Truncated, query)
	}
	check("mode=semantic&include_deleted=true", false)
	check("mode=hybrid&include_deleted=true", false)
	_, _, err := spoke.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Body: "unrelated update", Author: "tester"})
	require.NoError(t, err)
	check("mode=semantic", true)
	check("mode=hybrid", true)
	check("mode=lexical&include_deleted=true", true)
}

func TestDirectSpokeSearchAtCandidateCap(t *testing.T) {
	search.SetCandidateLimitsForTest(t, 1, 3)
	spoke, replica, _, _ := daemontest.NewDirectSpokeSearchFixture(t)
	resp, raw := daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=concept&mode=semantic&limit=2", replica.ID))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var body api.SearchResponse
	require.NoError(t, json.Unmarshal(raw, &body.Body))
	require.Len(t, body.Body.Results, 1)
	require.False(t, body.Body.Complete)
	require.True(t, body.Body.Truncated)
}

func TestDirectSpokeSearchUnfilteredHubCeiling(t *testing.T) {
	page := spokeCeilingPage(t, 1, 2)
	require.Len(t, page.Body.Results, 1)
	require.Contains(t, page.Body.DegradedReason, "hub search: semantic search reached the candidate ceiling")
	require.False(t, page.Body.Complete)
	require.True(t, page.Body.Truncated)
}

func TestDirectSpokeSearchFullProbe(t *testing.T) {
	page := spokeCeilingPage(t, 3, 1)
	require.Len(t, page.Body.Results, 1)
	require.False(t, page.Body.Degraded, page.Body.DegradedReason)
	require.False(t, page.Body.Complete)
	require.True(t, page.Body.Truncated)
}

func spokeCeilingPage(t *testing.T, issues, limit int) api.SearchResponse {
	t.Helper()
	search.SetCandidateLimitsForTest(t, 4, 6)
	ctx := t.Context()
	idx := daemontest.OpenTestVectorIndex(t)
	emb := daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0})
	hub, spoke, project, replica, issue, token := daemontest.CreateClaimForwardingPair(t, "pull", func(cfg *httpd.Config) { cfg.Embedder, cfg.VectorIndex = emb, idx })
	require.NoError(t, config.WriteFederationCredential(replica.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: project.ID, Token: token}))
	for i := 1; i < issues; i++ {
		_, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("another issue %d", i), Author: "tester"})
		require.NoError(t, err)
	}
	// Comments fill the hub's deep window but collapse to one issue on the spoke.
	for range search.KnnDeepLimit + 1 {
		_, _, err := hub.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "first reply"})
		require.NoError(t, err)
	}
	idx.SetCommentEmbeddings(true)
	require.NoError(t, search.NewReconciler(hub.DB, idx, emb, search.ReconcilerConfig{BatchSize: 64}).ReconcileOnce(ctx))

	var page api.SearchResponse
	daemontest.EnvGetJSON(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=concept&mode=semantic&limit=%d", replica.ID, limit), &page.Body)
	return page
}

func TestDirectSpokeSearchHybridCandidateCeiling(t *testing.T) {
	search.SetCandidateLimitsForTest(t, 20, 60)
	ctx := t.Context()
	idx := daemontest.OpenTestVectorIndex(t)
	emb := daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0})
	hub, spoke, project, replica, _, token := daemontest.CreateClaimForwardingPair(t, "pull", func(cfg *httpd.Config) { cfg.Embedder, cfg.VectorIndex = emb, idx })
	require.NoError(t, config.WriteFederationCredential(replica.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: project.ID, Token: token}))
	daemontest.SeedLabelCeilingCorpus(ctx, t, hub.DB, project.ID, search.KnnDeepLimit)
	require.NoError(t, search.NewReconciler(hub.DB, idx, daemontest.LabelAxisEmbedClient(t), search.ReconcilerConfig{BatchSize: 64}).ReconcileOnce(ctx))

	// Only a keyword match can fill the last slot past the vector ceiling.
	resp, raw := daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=target&mode=hybrid&label=bug&limit=%d", replica.ID, daemontest.CeilingSurvivors+1))
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), search.FilterCeilingReason)
}

func TestDirectSpokeSearchHubWithoutEmbeddings(t *testing.T) {
	ctx := t.Context()
	hub, spoke, project, replica, _, token := daemontest.CreateClaimForwardingPair(t, "pull")
	issue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "unpulled zebra", Author: "tester"})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(replica.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: project.ID, Token: token}))

	for _, mode := range []string{"", "&mode=auto"} {
		resp, raw := daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=zebra%s", replica.ID, mode))
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		var body struct {
			api.PageMetadata
			Mode           string `json:"mode"`
			Degraded       bool   `json:"degraded"`
			DegradedReason string `json:"degraded_reason"`
			Results        []struct {
				Issue     db.Issue `json:"issue"`
				MatchedIn []string `json:"matched_in"`
			} `json:"results"`
		}
		require.NoError(t, json.Unmarshal(raw, &body))
		require.Equal(t, "lexical", body.Mode)
		require.True(t, body.Degraded)
		require.False(t, body.Complete)
		require.True(t, body.Truncated)
		require.Contains(t, body.DegradedReason, "hub search: semantic search is unavailable; results are keyword-only")
		require.Len(t, body.Results, 1)
		require.Equal(t, issue.UID, body.Results[0].Issue.UID)
		require.Equal(t, []string{"title"}, body.Results[0].MatchedIn)
	}
	resp, raw := daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=claim&mode=hybrid", replica.ID))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), "claim target")
	require.Contains(t, string(raw), "embeddings are not configured")
}

func TestFederationSearchIndexUnavailable(t *testing.T) {
	t.Run("index unavailable", func(t *testing.T) {
		emb, err := embedding.New(embedding.Config{BaseURL: "https://example.test", Model: "example", Dims: 2})
		require.NoError(t, err)
		hub := testenv.New(t, func(cfg *httpd.Config) {
			cfg.Embedder, cfg.EmbeddingUnavailableReason = emb, "vector index unavailable"
		})
		project, _ := daemontest.CreateClaimHubIssue(t, hub)
		spoke := testenv.New(t)
		grant := daemontest.CreateClaimEnrollment(t, hub, project.ID, spoke.DB.InstanceUID(), "pull")
		path := fmt.Sprintf("/api/v1/projects/%d/federation/search?q=claim&auto=true", project.ID)
		resp, raw := daemontest.EnvDoRaw(t, hub, http.MethodGet, path, nil, map[string]string{"Authorization": "Bearer " + grant.Token})
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		require.Contains(t, string(raw), `"mode":"lexical"`)
		require.Contains(t, string(raw), "vector index unavailable")
	})
	t.Run("provider rejects credentials", func(t *testing.T) {
		ctx := t.Context()
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
		t.Cleanup(provider.Close)
		emb, err := embedding.New(embedding.Config{BaseURL: provider.URL, Model: "example", Dims: 2, Credential: config.EmbeddingCredential{Key: "example-key", Source: "inline"}})
		require.NoError(t, err)
		idx, err := vector.Open(ctx, filepath.Join(t.TempDir(), "vectors.db"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, idx.Close()) })
		hub := testenv.New(t, func(cfg *httpd.Config) { cfg.Embedder, cfg.VectorIndex = emb, idx })
		project, _ := daemontest.CreateClaimHubIssue(t, hub)
		_, err = idx.RefreshMirror(ctx, hub.DB, nil)
		require.NoError(t, err)
		key := emb.Generation().Fingerprint()
		require.NoError(t, idx.EnsureBuilding(ctx, key, emb.Generation()))
		_, err = idx.Fill(ctx, key, daemontest.LeaseRecoveryEmbedder{}.EncodeFunc(), 64, nil, nil)
		require.NoError(t, err)
		require.NoError(t, idx.CutOver(ctx, key))
		spoke := testenv.New(t)
		grant := daemontest.CreateClaimEnrollment(t, hub, project.ID, spoke.DB.InstanceUID(), "pull")
		path := fmt.Sprintf("/api/v1/projects/%d/federation/search?q=claim", project.ID)
		headers := map[string]string{"Authorization": "Bearer " + grant.Token}
		resp, raw := daemontest.EnvDoRaw(t, hub, http.MethodGet, path+"&auto=true", nil, headers)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		require.Contains(t, string(raw), `"mode":"lexical"`)
		require.Contains(t, string(raw), "rejected the API key")
		require.Contains(t, string(raw), "claim target")
		resp, raw = daemontest.EnvDoRaw(t, hub, http.MethodGet, path, nil, headers)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))
	})
}

func TestOffSpokeUsesLocalWordSearch(t *testing.T) {
	var calls atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(hub.Close)
	spoke := testenv.New(t, func(cfg *httpd.Config) { cfg.EmbeddingsOff = true })
	project, err := spoke.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	_, _, err = spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "pending zebra", Author: "tester"})
	require.NoError(t, err)
	_, err = spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: 1, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: 1, Token: "test-token", AllowInsecure: true}))
	resp, raw := daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=zebra", project.ID))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), "pending zebra")
	require.Equal(t, "false", resp.Header.Get("X-Kata-Embeddings-Configured"))
	require.Zero(t, calls.Load())
}

func TestDirectSpokeSearchLocalWords(t *testing.T) {
	ctx := t.Context()
	spoke, replica, _, _ := daemontest.NewDirectSpokeSearchFixture(t)
	local, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: replica.ID, Title: "pending zebra", Author: "tester"})
	require.NoError(t, err)
	resp, raw := daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=zebra", replica.ID))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var body struct {
		Results []struct {
			Issue db.Issue `json:"issue"`
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	found := false
	for _, hit := range body.Results {
		found = found || hit.Issue.UID == local.UID
	}
	require.True(t, found)
}

func TestDirectSpokeSearchReportsUnavailableHub(t *testing.T) {
	hub, spoke, hubProject, replica, _, token := daemontest.CreateClaimForwardingPair(t, "pull")
	require.NoError(t, config.WriteFederationCredential(replica.UID, config.FederationCredential{
		HubURL: hub.URL, HubProjectID: hubProject.ID, Token: token, Actor: "tester", Capabilities: "pull",
	}))
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("auto") == "true" {
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`{"hits":[],"bounded":false}`))
	}))
	t.Cleanup(slow.Close)
	daemontest.SetClaimBindingHubURL(t, spoke, replica.ID, slow.URL)
	for _, mode := range []string{"semantic", "hybrid"} {
		resp, body := daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=claim&mode=%s", replica.ID, mode))
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	}
	resp, body := daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=claim", replica.ID))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Contains(t, string(body), `"mode":"lexical"`)
	require.Contains(t, string(body), `"degraded":true`)
	require.Contains(t, string(body), "claim target")
	daemontest.SetClaimBindingHubURL(t, spoke, replica.ID, hub.URL)
	resp, body = daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=claim&mode=semantic", replica.ID))
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, string(body))
	require.Contains(t, string(body), `"code":"hub_search_failed"`)
	require.NotContains(t, string(body), "hub unreachable")
	require.Contains(t, string(body), "embeddings are not configured")
	busy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "2")
		http.Error(w, "Rate exceeded.", http.StatusTooManyRequests)
	}))
	t.Cleanup(busy.Close)
	daemontest.SetClaimBindingHubURL(t, spoke, replica.ID, busy.URL)
	resp, body = daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=claim&mode=hybrid", replica.ID))
	daemontest.AssertAPIError(t, resp.StatusCode, body, http.StatusTooManyRequests, "server_busy")
	resp, body = daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=claim&mode=semantic", replica.ID))
	daemontest.AssertAPIError(t, resp.StatusCode, body, http.StatusTooManyRequests, "server_busy")
	resp, body = daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=claim", replica.ID))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Contains(t, string(body), `"degraded":true`)
	require.Contains(t, string(body), "claim target")
	stalled := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(stalled.Close)
	daemontest.SetClaimBindingHubURL(t, spoke, replica.ID, stalled.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	path := fmt.Sprintf("%s/api/v1/projects/%d/search?q=claim&mode=semantic", spoke.URL, replica.ID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	require.NoError(t, err)
	response, err := spoke.HTTP.Do(req)
	require.NoError(t, err)
	body, err = io.ReadAll(response.Body)
	require.NoError(t, errors.Join(err, response.Body.Close()))
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode, string(body))
	require.Contains(t, string(body), `"code":"hub_unreachable"`)
	stalled.Close()
	resp, body = daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=claim&mode=hybrid", replica.ID))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Contains(t, string(body), "hub unreachable")
	require.Contains(t, string(body), "claim target")
	older := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(older.Close)
	daemontest.SetClaimBindingHubURL(t, spoke, replica.ID, older.URL)
	path = fmt.Sprintf("/api/v1/projects/%d/search?q=claim", replica.ID)
	resp, body = daemontest.EnvGetRaw(t, spoke, path+"&mode=semantic")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, string(body))
	resp, body = daemontest.EnvGetRaw(t, spoke, path+"&mode=hybrid")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Contains(t, string(body), `"mode":"lexical"`)
	require.Contains(t, string(body), `"degraded":true`)
	require.Contains(t, string(body), "claim target")
}

func TestDirectSpokeSearchHybridSlowProvider(t *testing.T) {
	ctx := t.Context()
	var calls atomic.Int32
	emb, err := embedding.New(embedding.Config{Model: "example", Dims: 2, Endpoint: func(ctx context.Context) (string, error) {
		calls.Add(1)
		<-ctx.Done()
		return "", ctx.Err()
	}})
	require.NoError(t, err)
	idx := daemontest.OpenTestVectorIndex(t)
	key := emb.Generation().Fingerprint()
	require.NoError(t, idx.EnsureBuilding(ctx, key, emb.Generation()))
	require.NoError(t, idx.CutOver(ctx, key))
	hub, spoke, project, replica, _, token := daemontest.CreateClaimForwardingPair(t, "pull", func(cfg *httpd.Config) { cfg.Embedder, cfg.VectorIndex = emb, idx })
	require.NoError(t, config.WriteFederationCredential(replica.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: project.ID, Token: token}))
	resp, raw := daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=claim&mode=hybrid", replica.ID))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), "claim target")
	require.Contains(t, string(raw), "hub search failed: ")
	require.Contains(t, string(raw), "deadline exceeded")
	require.EqualValues(t, 1, calls.Load())
}

func TestDirectSpokeSearchWaitsForHubFallback(t *testing.T) {
	_, spoke, project, replica, issue, token := daemontest.CreateClaimForwardingPair(t, "pull")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(3200 * time.Millisecond):
			assert.NoError(t, json.MarshalWrite(w, map[string]any{"hits": []any{map[string]any{"issue": issue, "score": 1, "matched_in": []string{"title"}}}, "mode": "lexical", "degraded_reason": "keyword-only"}))
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	daemontest.SetClaimBindingHubURL(t, spoke, replica.ID, server.URL)
	require.NoError(t, config.WriteFederationCredential(replica.UID, config.FederationCredential{HubURL: server.URL, HubProjectID: project.ID, Token: token}))
	resp, raw := daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=concept", replica.ID))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), issue.UID)
	require.Contains(t, string(raw), "keyword-only")
}

func TestDirectSpokeSearchRejectsUnknownHubMode(t *testing.T) {
	hub, spoke, project, replica, _, token := daemontest.CreateClaimForwardingPair(t, "pull")
	remote, _, err := hub.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "unpulled claim", Author: "tester"})
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"hits": []any{map[string]any{"issue": remote, "score": 1}}, "mode": "future"}))
	}))
	t.Cleanup(server.Close)
	daemontest.SetClaimBindingHubURL(t, spoke, replica.ID, server.URL)
	require.NoError(t, config.WriteFederationCredential(replica.UID, config.FederationCredential{HubURL: server.URL, HubProjectID: project.ID, Token: token}))
	path := fmt.Sprintf("/api/v1/projects/%d/search?q=claim", replica.ID)
	resp, raw := daemontest.EnvGetRaw(t, spoke, path)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), `"degraded":true`)
	require.Contains(t, string(raw), "unsupported hub search mode")
	require.NotContains(t, string(raw), remote.UID)
	resp, raw = daemontest.EnvGetRaw(t, spoke, path+"&mode=semantic")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), `"code":"hub_search_failed"`)
}

func TestDirectSpokeSearchOlderHubLabelsSemantic(t *testing.T) {
	_, spoke, project, replica, issue, token := daemontest.CreateClaimForwardingPair(t, "pull")
	older := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "true", r.URL.Query().Get("auto"))
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"hits": []any{map[string]any{"issue": issue, "score": 1}}, "bounded": false}))
	}))
	t.Cleanup(older.Close)
	daemontest.SetClaimBindingHubURL(t, spoke, replica.ID, older.URL)
	require.NoError(t, config.WriteFederationCredential(replica.UID, config.FederationCredential{HubURL: older.URL, HubProjectID: project.ID, Token: token}))
	resp, raw := daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=concept", replica.ID))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var body struct {
		Results []struct {
			Issue     db.Issue `json:"issue"`
			MatchedIn []string `json:"matched_in"`
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	require.Len(t, body.Results, 1)
	require.Equal(t, issue.UID, body.Results[0].Issue.UID)
	require.Equal(t, []string{"semantic"}, body.Results[0].MatchedIn)
}

func TestFederationSearchRequiresPullEnrollment(t *testing.T) {
	hub, spoke, project, _, _, _ := daemontest.CreateClaimForwardingPair(t, "pull")
	path := fmt.Sprintf("/api/v1/projects/%d/federation/search?q=claim", project.ID)
	push := daemontest.CreateClaimEnrollment(t, hub, project.ID, spoke.DB.InstanceUID(), "push")
	resp, body := daemontest.EnvDoRaw(t, hub, http.MethodGet, path, nil, map[string]string{"Authorization": "Bearer " + push.Token})
	require.Equal(t, http.StatusForbidden, resp.StatusCode, string(body))
	parent, _, err := hub.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{Actor: "tester", AdminActor: "admin", PlaintextToken: "relay-parent-search-token"})
	require.NoError(t, err)
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, hub.DB.PinRootAuthority(t.Context(), db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: hub.DB.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	relay, err := hub.DB.CreateRelayEnrollment(t.Context(), db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: spoke.DB.InstanceUID(), ProtocolVersion: db.RelayProtocolVersion, Token: "relay-search-token"})
	require.NoError(t, err)
	resp, body = daemontest.EnvDoRaw(t, hub, http.MethodGet, path, nil, map[string]string{"Authorization": "Bearer " + relay.Token})
	require.Equal(t, http.StatusForbidden, resp.StatusCode, string(body))
	require.Contains(t, string(body), "relay_protocol_required")
}

func TestDirectSpokeSearchProjectAccessPrecedesHub(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	store, err := testfix.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	f := daemontest.NewProjectAccessFixture(t, store)
	var calls atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(hub.Close)
	_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: f.Private.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: 1, HubProjectUID: f.Private.UID, Actor: "member", Enabled: true})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(f.Private.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: 1, Token: "pull-test-token"}))
	path := fmt.Sprintf("/api/v1/projects/%d/search?q=claim&mode=semantic", f.Private.ID)
	status, _, body := f.Request(t, http.MethodGet, path, "nonmember", nil, nil)
	require.Equal(t, http.StatusNotFound, status, string(body))
	require.Zero(t, calls.Load())
	status, _, body = f.Request(t, http.MethodGet, path, "member", nil, nil)
	require.Equal(t, http.StatusServiceUnavailable, status, string(body))
	require.EqualValues(t, 1, calls.Load())
}

// A local caller with the default 5 s budget still gets the lexical fallback
// when the spoke's remote hub accepts the search and never answers.
func TestDirectSpokeSearchFallsBackBeforeLocalCallerTimesOutOnSilentRemoteHub(t *testing.T) {
	hub, spoke, hubProject, replica, _, token := daemontest.CreateClaimForwardingPair(t, "pull")
	require.NoError(t, config.WriteFederationCredential(replica.UID, config.FederationCredential{
		HubURL: hub.URL, HubProjectID: hubProject.ID, Token: token, Actor: "tester", Capabilities: "pull",
	}))
	var reached atomic.Bool
	silent := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		reached.Store(true)
		<-r.Context().Done()
	}))
	t.Cleanup(silent.Close)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, silent.Listener.Addr().String())
	}
	t.Cleanup(transport.CloseIdleConnections)
	previous := httpurl.RemoteTransport
	httpurl.RemoteTransport = transport
	t.Cleanup(func() { httpurl.RemoteTransport = previous })
	binding, err := spoke.DB.FederationBindingByProject(t.Context(), replica.ID)
	require.NoError(t, err)
	binding.HubURL = "http://hub.example"
	binding.AllowInsecure = true
	_, err = spoke.DB.UpsertFederationBinding(t.Context(), binding)
	require.NoError(t, err)
	client, err := clientpkg.NewHTTPClientForTarget(t.Context(), spoke.URL, clientpkg.TargetAuth{}, clientpkg.Opts{Timeout: clientpkg.DefaultHTTPTimeout})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("%s/api/v1/projects/%d/search?q=claim", spoke.URL, replica.ID), nil)
	require.NoError(t, err)

	response, err := client.Do(req)

	require.True(t, reached.Load(), "remote hub received the search")
	require.NoError(t, err, "local search should return the daemon's lexical fallback")
	t.Cleanup(func() { _ = response.Body.Close() })
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode, string(body))
	require.Contains(t, string(body), `"degraded":true`)
	require.Contains(t, string(body), "claim target")
}

func TestDirectSpokeSearchSuccessorOnlyForLocalRows(t *testing.T) {
	ctx := t.Context()
	hub, spoke, replica, hubIssue, _ := daemontest.NewDirectSpokeSearchFixtureWithHub(t)
	_, _, changed, err := hub.DB.CloseIssueWithEvents(ctx, hubIssue.ID, "superseded", "tester", "Replaced on the hub.", nil)
	require.NoError(t, err)
	require.True(t, changed)
	replacement, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: replica.ID, Title: "replacement plan", Author: "tester"})
	require.NoError(t, err)
	local, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: replica.ID, Title: "pending zebra", Author: "tester"})
	require.NoError(t, err)
	copyOfHub, err := spoke.DB.IssueByUID(ctx, hubIssue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	evidence := []db.Evidence{{Type: "superseded-by", IssueRef: replacement.UID}}
	for _, id := range []int64{copyOfHub.ID, local.ID} {
		_, _, changed, err := spoke.DB.CloseIssueWithEvents(ctx, id, "superseded", "tester", "Replaced by a newer plan.", evidence)
		require.NoError(t, err)
		require.True(t, changed)
	}

	search := func(query string) map[string]*struct{ ShortID string } {
		t.Helper()
		resp, raw := daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?%s", replica.ID, query))
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		var body struct {
			Results []struct {
				Issue     db.Issue `json:"issue"`
				Successor *struct {
					ShortID string `json:"short_id"`
				} `json:"successor"`
			} `json:"results"`
		}
		require.NoError(t, json.Unmarshal(raw, &body))
		got := map[string]*struct{ ShortID string }{}
		for _, hit := range body.Results {
			if hit.Successor == nil {
				got[hit.Issue.UID] = nil
			} else {
				got[hit.Issue.UID] = &struct{ ShortID string }{hit.Successor.ShortID}
			}
		}
		return got
	}

	hubHits := search("q=concept&mode=semantic")
	succ, ok := hubHits[hubIssue.UID]
	require.True(t, ok, "the hub row must be in the semantic results")
	require.Nil(t, succ, "a hit served by the hub must not carry a local successor")

	localHits := search("q=zebra&mode=lexical")
	succ, ok = localHits[local.UID]
	require.True(t, ok, "the local row must be in the lexical results")
	require.NotNil(t, succ)
	require.Equal(t, replacement.ShortID, succ.ShortID)
}

func TestDirectSpokeSearchHubTitleOverridesLocalComment(t *testing.T) {
	ctx := t.Context()
	hub, spoke, project, replica, issue, token := daemontest.CreateClaimForwardingPair(t, "pull")
	require.NoError(t, config.WriteFederationCredential(replica.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: project.ID, Token: token}))
	_, err := hub.DB.ExecContext(ctx, "UPDATE issues SET title='zebra' WHERE uid=?", issue.UID)
	require.NoError(t, err)
	local, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: replica.ID, Title: "Packing", Author: "tester"})
	require.NoError(t, err)
	_, _, err = spoke.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: local.ID, Author: "tester", Body: "zebra zebra zebra"})
	require.NoError(t, err)
	_, _, err = spoke.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "use zebra crates for packing"})
	require.NoError(t, err)
	var page struct {
		Results []api.SearchHit `json:"results"`
	}
	daemontest.EnvGetJSON(t, spoke, daemontest.ProjectPath(replica.ID)+"/search?q=zebra&mode=auto", &page)
	require.Len(t, page.Results, 2)
	require.Equal(t, issue.UID, page.Results[1].Issue.UID)
	require.Equal(t, []string{"title"}, page.Results[1].MatchedIn)
	require.Nil(t, page.Results[1].MatchedComment)
}
