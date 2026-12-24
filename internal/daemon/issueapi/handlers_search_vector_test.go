package issueapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/search"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func TestSearchEndpointReturnsAvailablePageAtCandidateCeiling(t *testing.T) {
	search.SetCandidateLimitsForTest(t, 20, 60)
	ctx := t.Context()
	store := testfix.OpenStore(t)
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	daemontest.SeedLabelCeilingCorpus(ctx, t, store, project.ID, search.KnnDeepLimit)

	idx := daemontest.OpenTestVectorIndex(t)
	require.NoError(t, search.NewReconciler(store, idx, daemontest.LabelAxisEmbedClient(t), search.ReconcilerConfig{BatchSize: 64}).ReconcileOnce(ctx))
	srv := testenv.NewServer(httpd.Config{DB: store, VectorIndex: idx, Embedder: daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0})})
	server := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		server.Close()
		_ = srv.Close()
	})
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("%s/api/v1/projects/%d/search?q=login+race&mode=semantic&limit=%d&label=bug", server.URL, project.ID, daemontest.CeilingSurvivors), nil)
	require.NoError(t, reqErr)
	response, err := server.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusOK, response.StatusCode)

	var got struct {
		Complete       bool   `json:"complete"`
		Truncated      bool   `json:"truncated"`
		Degraded       bool   `json:"degraded"`
		DegradedReason string `json:"degraded_reason"`
		NextCursor     string `json:"next_cursor"`
		Results        []struct {
			Issue db.Issue `json:"issue"`
		} `json:"results"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&got))
	require.False(t, got.Complete, "the response cannot prove exhaustion past the candidate ceiling")
	require.True(t, got.Truncated, "the reachable page must advertise possible results beyond the ceiling")
	require.True(t, got.Degraded, "the response must report that semantic results may be incomplete")
	require.Equal(t, search.FilterCeilingReason, got.DegradedReason)
	require.Empty(t, got.NextCursor, "only lexical oldest search supports continuation cursors")
	require.Len(t, got.Results, daemontest.CeilingSurvivors)
	for _, result := range got.Results {
		require.Contains(t, result.Issue.Title, "labeled login race")
	}
}

func TestSearchEndpointHybridHonorsRequestedLimitAboveCandidateCap(t *testing.T) {
	search.SetCandidateLimitsForTest(t, 20, 60)
	ctx := t.Context()
	store := testfix.OpenStore(t)
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)

	const perLeg = 15 // together more than the fetch cap
	for i := range perLeg {
		_, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: fmt.Sprintf("hybridresultneedle lexical %03d", i), Author: "example-author",
		})
		require.NoError(t, err)
		_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: fmt.Sprintf("semanticcandidate %03d", i), Author: "example-author",
		})
		require.NoError(t, err)
	}

	idx := daemontest.OpenTestVectorIndex(t)
	emb := daemontest.MappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
		if text == "hybridresultneedle" {
			return []float32{1, 0, 0, 0}
		}
		if strings.Contains(text, "hybridresultneedle") {
			return []float32{0, 1, 0, 0}
		}
		return []float32{1, 0, 0, 0}
	})
	require.NoError(t, search.NewReconciler(store, idx, emb, search.ReconcilerConfig{BatchSize: 64}).ReconcileOnce(ctx))

	srv := testenv.NewServer(httpd.Config{DB: store, VectorIndex: idx, Embedder: emb})
	server := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		server.Close()
		_ = srv.Close()
	})
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("%s/api/v1/projects/%d/search?q=hybridresultneedle&mode=hybrid&limit=%d", server.URL, project.ID, perLeg*2), nil)
	require.NoError(t, reqErr)
	response, err := server.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusOK, response.StatusCode)

	var got struct {
		Truncated bool `json:"truncated"`
		Results   []struct {
			Issue db.Issue `json:"issue"`
		} `json:"results"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&got))
	require.Equal(t, perLeg*2, len(got.Results), "hybrid merge should honor the requested result limit across both candidate legs")
	require.True(t, got.Truncated, "hybrid search remains conservatively incomplete without a continuation cursor")
}
