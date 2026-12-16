package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/vector"
)

func TestHybridSearchHubFiltersAndCeiling(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	project, err := store.CreateProject(ctx, "shared")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "login", Author: "tester"})
	require.NoError(t, err)
	_, err = store.AddLabel(ctx, issue.ID, "bug", "tester")
	require.NoError(t, err)
	params := hybridParams{ProjectID: project.ID, Query: "login", Limit: 2, Requested: "semantic", Labels: []string{"bug"}, Hub: func(_ context.Context, p hybridParams, _ int) ([]api.FederationSearchHit, bool, error) {
		require.Equal(t, []string{"bug"}, p.Labels)
		return []api.FederationSearchHit{{Issue: issue, Score: 0.9}}, true, nil
	}}
	_, err = hybridSearch(ctx, store, nil, nil, params)
	require.ErrorContains(t, err, filterCeilingReason)
	params.Requested = "auto"
	result, err := hybridSearch(ctx, store, nil, nil, params)
	require.NoError(t, err)
	require.True(t, result.Degraded)
	require.Equal(t, filterCeilingReason, result.DegradedReason)
	require.Len(t, result.Hits, 1)
	require.Equal(t, issue.UID, result.Hits[0].Issue.UID)
}

func TestHybridSearchHubFindsLiveHitAfterDeletedWindow(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	project, err := store.CreateProject(ctx, "shared")
	require.NoError(t, err)
	hits := make([]api.FederationSearchHit, 0, 51)
	for range 50 {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "deleted locally", Author: "tester"})
		require.NoError(t, err)
		_, _, _, err = store.SoftDeleteIssue(ctx, issue.ID, "tester", "")
		require.NoError(t, err)
		hits = append(hits, api.FederationSearchHit{Issue: issue, Score: 0.9})
	}
	live, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "live issue", Author: "tester"})
	require.NoError(t, err)
	hits = append(hits, api.FederationSearchHit{Issue: live, Score: 0.8})
	params := hybridParams{ProjectID: project.ID, Query: "test", Limit: 1, Requested: "semantic", Hub: func(_ context.Context, _ hybridParams, fetch int) ([]api.FederationSearchHit, bool, error) {
		return hits[:min(fetch, len(hits))], false, nil
	}}
	result, err := hybridSearch(ctx, store, nil, nil, params)
	require.NoError(t, err)
	require.Len(t, result.Hits, 1)
	require.Equal(t, live.UID, result.Hits[0].Issue.UID)
}

func TestHybridSearchHubReconcilesLocalIdentity(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	project, err := store.CreateProject(ctx, "shared")
	require.NoError(t, err)
	other, err := store.CreateProject(ctx, "other")
	require.NoError(t, err)
	live, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "local title", Author: "tester"})
	require.NoError(t, err)
	moved, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "moved locally", Author: "tester"})
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: moved.ID, FromProjectID: project.ID, ToProjectID: other.ID, IfMatchRev: moved.Revision, Actor: "tester"})
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, live.ID, "done", "tester", "completed", nil)
	require.NoError(t, err)
	unpulled := db.Issue{ID: live.ID, UID: "01HZNQ7VFPK1XGD8R5MABXD4EX", Title: "hub only", Status: "open"}
	hubCopy := live
	hubCopy.Title = "hub title"
	hubCopy.ShortID = "hub-ref"
	params := hybridParams{ProjectID: project.ID, Query: "test", Limit: 10, Requested: "semantic", Status: "open", Hub: func(context.Context, hybridParams, int) ([]api.FederationSearchHit, bool, error) {
		return []api.FederationSearchHit{{Issue: hubCopy, Score: 0.9}, {Issue: moved, Score: 0.75}, {Issue: unpulled, Score: 0.7}}, false, nil
	}}
	result, err := hybridSearch(ctx, store, nil, nil, params)
	require.NoError(t, err)
	require.Len(t, result.Hits, 3)
	require.Equal(t, live.ID, result.Hits[0].Issue.ID)
	require.Equal(t, live.ShortID, result.Hits[0].Issue.ShortID)
	require.Equal(t, "hub title", result.Hits[0].Issue.Title)
	require.True(t, result.Hits[0].Remote, "hub rows are marked so their local close evidence is not trusted")
	require.Equal(t, "open", result.Hits[0].Issue.Status)
	require.Equal(t, moved.UID, result.Hits[1].Issue.ShortID)
	require.Zero(t, result.Hits[1].Issue.ID)
	require.Equal(t, unpulled.UID, result.Hits[2].Issue.ShortID)
	require.Zero(t, result.Hits[2].Issue.ID)
	require.Equal(t, project.ID, result.Hits[2].Issue.ProjectID)
	params.Labels = []string{"absent-locally"}
	result, err = hybridSearch(ctx, store, nil, nil, params)
	require.NoError(t, err)
	require.Len(t, result.Hits, 3)
	require.Equal(t, live.UID, result.Hits[0].Issue.UID)
	require.Equal(t, unpulled.UID, result.Hits[2].Issue.UID)
}

func TestHybridSearchHubDeletedHitsExhaustCap(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	project, err := store.CreateProject(ctx, "shared")
	require.NoError(t, err)
	hits := make([]api.FederationSearchHit, 0, 201)
	for range 200 {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "deleted locally", Author: "tester"})
		require.NoError(t, err)
		_, _, _, err = store.SoftDeleteIssue(ctx, issue.ID, "tester", "")
		require.NoError(t, err)
		hits = append(hits, api.FederationSearchHit{Issue: issue, Score: 0.9})
	}
	live, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "live issue", Author: "tester"})
	require.NoError(t, err)
	hits = append(hits, api.FederationSearchHit{Issue: live, Score: 0.8})
	params := hybridParams{ProjectID: project.ID, Query: "test", Limit: 1, Requested: "semantic", Hub: func(_ context.Context, _ hybridParams, fetch int) ([]api.FederationSearchHit, bool, error) {
		return hits[:min(fetch, len(hits))], false, nil
	}}
	_, err = hybridSearch(ctx, store, nil, nil, params)
	require.ErrorContains(t, err, filterCeilingReason)
	var modeErr *modeError
	require.ErrorAs(t, err, &modeErr)
	require.Equal(t, http.StatusServiceUnavailable, modeErr.Status())
}

func TestHybridSearchHubPreservesLexicalTitle(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	project, err := store.CreateProject(ctx, "shared")
	require.NoError(t, err)
	local, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "local title", Author: "tester"})
	require.NoError(t, err)
	hubCopy := local
	hubCopy.Title = "hub title"
	params := hybridParams{ProjectID: project.ID, Query: "local", Limit: 10, Requested: "hybrid", Hub: func(context.Context, hybridParams, int) ([]api.FederationSearchHit, bool, error) {
		return []api.FederationSearchHit{{Issue: hubCopy, Score: 0.9}}, false, nil
	}}
	result, err := hybridSearch(ctx, store, nil, nil, params)
	require.NoError(t, err)
	require.Len(t, result.Hits, 1)
	require.Equal(t, "local title", result.Hits[0].Issue.Title)
}

func TestHybridSearchHubLexicalRanking(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	project, err := store.CreateProject(ctx, "shared")
	require.NoError(t, err)
	local, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "zebra local", Author: "tester"})
	require.NoError(t, err)
	stale, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "old title", Author: "tester"})
	require.NoError(t, err)
	hubCopy := stale
	hubCopy.ID, hubCopy.ShortID, hubCopy.Title = 100, "hub-ref", "zebra hub title"
	localHubCopy := local
	localHubCopy.ID, localHubCopy.ShortID, localHubCopy.Title = 102, "hub-local", "zebra hub copy"
	remote := db.Issue{ID: 101, UID: "01HZNQ7VFPK1XGD8R5MABXD4EX", ShortID: "remote", Title: "zebra remote"}
	mode := "lexical"
	params := hybridParams{ProjectID: project.ID, Query: "zebra", Limit: 10, Requested: "auto", HubMode: &mode, Hub: func(context.Context, hybridParams, int) ([]api.FederationSearchHit, bool, error) {
		return []api.FederationSearchHit{{Issue: hubCopy, Score: 0.8}, {Issue: remote, Score: 0.7}, {Issue: localHubCopy, Score: 0.6}}, false, nil
	}}
	result, err := hybridSearch(ctx, store, nil, nil, params)
	require.NoError(t, err)
	require.Equal(t, modeLexical, result.Mode)
	require.Len(t, result.Hits, 3)
	require.Equal(t, local.UID, result.Hits[0].Issue.UID)
	require.Equal(t, local.Title, result.Hits[0].Issue.Title)
	require.NotEqual(t, 0.6, result.Hits[0].Score)
	require.Equal(t, stale.UID, result.Hits[1].Issue.UID)
	require.Equal(t, stale.ID, result.Hits[1].Issue.ID)
	require.Equal(t, stale.ShortID, result.Hits[1].Issue.ShortID)
	require.Equal(t, "zebra hub title", result.Hits[1].Issue.Title)
	require.Equal(t, 0.8, result.Hits[1].Score)
	require.Equal(t, remote.UID, result.Hits[2].Issue.UID)
	require.Equal(t, 0.7, result.Hits[2].Score)
}

func TestHybridSearchLexicalWhenUnconfigured(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, _ := store.CreateProject(ctx, "spoke-project")
	if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: proj.ID, Title: "login race", Body: "x", Author: "a"}); err != nil {
		t.Fatal(err)
	}

	res, err := hybridSearch(ctx, store, nil /*idx*/, nil /*embedder*/, hybridParams{
		ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Mode != modeLexical || res.Degraded {
		t.Fatalf("unconfigured should be lexical, not degraded: %#v", res)
	}
	if len(res.Hits) != 1 {
		t.Fatalf("expected the lexical hit to survive, got %d", len(res.Hits))
	}
}

// failingEmbedClient builds a real *embedding.Client pointed at a server that
// always errors, so the vector leg fails the way an unreachable endpoint would.
func failingEmbedClient(t *testing.T, status int) *embedding.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":"unavailable"}`))
	}))
	t.Cleanup(srv.Close)
	c, err := embedding.New(embedding.Config{Credential: config.EmbeddingCredential{Key: "example-key", Source: "inline"}, BaseURL: srv.URL, Model: "m", Dims: 2})
	if err != nil {
		t.Fatalf("new embedding client: %v", err)
	}
	return c
}

// fixedVectorEmbedClient builds a real *embedding.Client (model "m") pointed
// at a stub server that always returns vec for every input, regardless of
// text. Tests use it to make both the fill and the query embed deterministic,
// so every indexed document scores identically and the test isolates
// project/deleted filtering rather than ranking.
func fixedVectorEmbedClient(t *testing.T, vec []float32) *embedding.Client {
	t.Helper()
	return fixedVectorEmbedClientModel(t, "m", vec)
}

// fixedVectorEmbedClientModel is fixedVectorEmbedClient with a caller-chosen
// model name, for tests that need two clients whose generation fingerprints
// differ while their dimensionality matches.
func fixedVectorEmbedClientModel(t *testing.T, model string, vec []float32) *embedding.Client {
	t.Helper()
	return mappedVectorEmbedClient(t, model, len(vec), func(string) []float32 { return vec })
}

// mappedVectorEmbedClient builds a real *embedding.Client whose stub server
// returns vecFor(input) per input, so tests can craft content-dependent
// vectors (e.g. distractors on one axis, the target off-axis).
func mappedVectorEmbedClient(t *testing.T, model string, dims int, vecFor func(string) []float32) *embedding.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data := make([]map[string]any, len(req.Input))
		for i, in := range req.Input {
			data[i] = map[string]any{"embedding": vecFor(in)}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	c, err := embedding.New(embedding.Config{BaseURL: srv.URL, Model: model, Dims: dims})
	if err != nil {
		t.Fatalf("new embedding client: %v", err)
	}
	return c
}

// activateFixedGeneration runs a reconciler cycle with a fixed-vector
// embedding client (model "m", the same generation fingerprint as
// fixedVectorEmbedClient) so idx has an active generation containing every
// issue currently in store. Tests that need a populated sidecar call this
// once after creating their fixtures.
func activateFixedGeneration(ctx context.Context, t *testing.T, store db.Storage, idx *vector.Index) {
	t.Helper()
	fillGeneration(ctx, t, store, idx, fixedVectorEmbedClient(t, []float32{1, 0, 0, 0}))
}

// fillGeneration runs one reconciler cycle with emb, filling and activating
// its generation.
func fillGeneration(ctx context.Context, t *testing.T, store db.Storage, idx *vector.Index, emb embedder) {
	t.Helper()
	r := NewReconciler(store, idx, emb, ReconcilerConfig{BatchSize: 64})
	if err := r.reconcileOnce(ctx); err != nil {
		t.Fatalf("reconcile once: %v", err)
	}
}

func TestHybridSearchAutoDegradesOnVectorFailure(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, _ := store.CreateProject(ctx, "spoke-project")
	if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: proj.ID, Title: "login race", Body: "x", Author: "a"}); err != nil {
		t.Fatal(err)
	}
	idx := openTestVectorIndex(t)
	activateFixedGeneration(ctx, t, store, idx)

	res, err := hybridSearch(ctx, store, idx, failingEmbedClient(t, http.StatusServiceUnavailable), hybridParams{
		ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "auto",
	})
	if err != nil {
		t.Fatalf("auto must degrade, not error: %v", err)
	}
	if res.Mode != modeLexical || !res.Degraded {
		t.Fatalf("auto with a failing embedder should degrade to labeled lexical: %#v", res)
	}
	if res.DegradedReason == "" {
		t.Fatal("degraded result must carry a reason")
	}
	if len(res.Hits) != 1 {
		t.Fatalf("degraded lexical must still return the FTS hit, got %d", len(res.Hits))
	}
}

func TestHybridSearchExplicitHybridLegFailureReturns503(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, _ := store.CreateProject(ctx, "spoke-project")
	if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: proj.ID, Title: "login race", Body: "x", Author: "a"}); err != nil {
		t.Fatal(err)
	}
	idx := openTestVectorIndex(t)
	activateFixedGeneration(ctx, t, store, idx)

	_, err := hybridSearch(ctx, store, idx, failingEmbedClient(t, http.StatusServiceUnavailable), hybridParams{
		ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "hybrid",
	})
	if err == nil {
		t.Fatal("explicit hybrid with a failing vector leg must error, not degrade")
	}
	var me *modeError
	if !errors.As(err, &me) {
		t.Fatalf("want *modeError, got %T: %v", err, err)
	}
	if me.Status() != 503 {
		t.Fatalf("leg failure under an explicit mode should be 503, got %d", me.Status())
	}
}

func TestVectorLegUnavailable_CredentialFailureWithNilIndexPreservesReason(t *testing.T) {
	for _, tc := range []struct{ name, state, reason string }{
		{"keyed", "rejected", "rejected the API key (401)"},
		{"keyless", "missing", "provider requires an API key (401)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store := newReconcilerTestStore(t)
			proj, err := store.CreateProject(ctx, "spoke-project")
			require.NoError(t, err)
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: proj.ID, Title: "login credential state", Body: "x", Author: "a",
			})
			require.NoError(t, err)

			emb := failingEmbedClient(t, http.StatusUnauthorized)
			if tc.state == "missing" {
				emb.SetCredential(config.EmbeddingCredential{Source: "none"})
			}
			_, err = emb.Embed(ctx, []string{"seed rejected credential health"})
			require.Error(t, err)
			require.Equal(t, tc.state, emb.CredentialHealth().Credential)

			result, err := hybridSearch(ctx, store, nil /*idx*/, emb, hybridParams{
				ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "auto",
			})
			require.NoError(t, err)
			require.Equal(t, modeLexical, result.Mode)
			require.True(t, result.Degraded)
			require.Contains(t, result.DegradedReason, tc.reason)
			require.Len(t, result.Hits, 1)
			require.Equal(t, issue.ID, result.Hits[0].Issue.ID)

			for _, mode := range []string{"semantic", "hybrid"} {
				_, err = hybridSearch(ctx, store, nil /*idx*/, emb, hybridParams{
					ProjectID: proj.ID, Query: "login", Limit: 10, Requested: mode,
				})
				var modeErr *modeError
				require.ErrorAs(t, err, &modeErr, "explicit %s should retain the credential rejection", mode)
				require.Equal(t, 400, modeErr.Status())
				require.Contains(t, modeErr.Error(), tc.reason)
			}

		})
	}
}

func TestHybridSearchScopedSemanticFailsClosedAndAutoUsesLexical(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "delegated login race", Author: "coordinator",
	})
	require.NoError(t, err)
	idx := openTestVectorIndex(t)
	activateFixedGeneration(ctx, t, store, idx)
	embedder := fixedVectorEmbedClient(t, []float32{1, 0, 0, 0})

	_, err = hybridSearch(ctx, store, idx, embedder, hybridParams{
		ProjectID: project.ID, Query: "login", Limit: 10, Requested: "semantic",
		AllowedIssueIDs: []int64{issue.ID},
	})
	var modeErr *modeError
	require.ErrorAs(t, err, &modeErr)
	require.Equal(t, 503, modeErr.Status())

	result, err := hybridSearch(ctx, store, idx, embedder, hybridParams{
		ProjectID: project.ID, Query: "login", Limit: 10, Requested: "auto",
		AllowedIssueIDs: []int64{issue.ID},
	})
	require.NoError(t, err)
	require.Equal(t, modeLexical, result.Mode)
	require.True(t, result.Degraded)
	require.Contains(t, result.DegradedReason, "issue-scoped")
	require.Len(t, result.Hits, 1)
	require.Equal(t, issue.ID, result.Hits[0].Issue.ID)
}

// TestVectorLegExcludesOtherProjectsAndDeleted covers the seam runVectorLeg
// added on top of kit's generation index: the index is daemon-global (one
// sidecar, all projects' content mirrored into it), so a raw KNN hit can
// belong to any project or point at content that has since been soft-deleted.
// hydrating against live kata.db rows must strip both before they ever reach
// a caller scoped to one project.
func TestVectorLegExcludesOtherProjectsAndDeleted(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)

	projA, err := store.CreateProject(ctx, "spoke-project-a")
	if err != nil {
		t.Fatal(err)
	}
	projB, err := store.CreateProject(ctx, "spoke-project-b")
	if err != nil {
		t.Fatal(err)
	}

	const sharedTitle = "shared login race across projects"
	liveA, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: projA.ID, Title: sharedTitle, Body: "x", Author: "a",
	})
	if err != nil {
		t.Fatal(err)
	}
	toDeleteA, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: projA.ID, Title: sharedTitle, Body: "x", Author: "a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: projB.ID, Title: sharedTitle, Body: "x", Author: "a",
	}); err != nil {
		t.Fatal(err)
	}

	idx := openTestVectorIndex(t)
	// Fill and activate while all three issues are still live, so all three
	// land in the sidecar's active generation.
	activateFixedGeneration(ctx, t, store, idx)

	// Soft-delete after filling: the sidecar still holds an embedding for it,
	// so only the live-row hydration in runVectorLeg can filter it out.
	if _, _, _, err := store.SoftDeleteIssue(ctx, toDeleteA.ID, "a", ""); err != nil {
		t.Fatal(err)
	}

	emb := fixedVectorEmbedClient(t, []float32{1, 0, 0, 0})
	res, err := hybridSearch(ctx, store, idx, emb, hybridParams{
		ProjectID: projA.ID, Query: "login race", Limit: 10, Requested: "semantic",
	})
	if err != nil {
		t.Fatalf("hybridSearch: %v", err)
	}
	if res.Mode != modeSemantic {
		t.Fatalf("explicit semantic must run as semantic, got %q", res.Mode)
	}
	if len(res.Hits) != 1 {
		t.Fatalf("expected exactly project A's live issue, got %d hits: %#v", len(res.Hits), res.Hits)
	}
	hit := res.Hits[0]
	if hit.Issue.UID != liveA.UID {
		t.Fatalf("hit = %q, want project A's live issue %q", hit.Issue.UID, liveA.UID)
	}
	if hit.Issue.ProjectID != projA.ID {
		t.Fatalf("hit project = %d, want %d", hit.Issue.ProjectID, projA.ID)
	}
	if len(hit.MatchedIn) != 1 || hit.MatchedIn[0] != "semantic" {
		t.Fatalf("matched_in = %v, want [\"semantic\"]", hit.MatchedIn)
	}
}

// TestVectorLegModelChangeBackfillUnavailable pins the model-change window:
// while the active generation was built under a different fingerprint than
// the configured embedder (same dims, so raw KNN would silently rank a
// new-model query vector against old-model stored vectors), the vector leg
// must refuse to serve — auto degrades labeled, explicit semantic is 503 —
// until the new generation cuts over.
func TestVectorLegModelChangeBackfillUnavailable(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, err := store.CreateProject(ctx, "spoke-project")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: proj.ID, Title: "login race", Body: "x", Author: "a",
	}); err != nil {
		t.Fatal(err)
	}
	idx := openTestVectorIndex(t)
	activateFixedGeneration(ctx, t, store, idx) // active generation under model "m"

	// Same dims, different model: the configured embedder's fingerprint no
	// longer matches the active generation.
	emb := fixedVectorEmbedClientModel(t, "m-next", []float32{1, 0, 0, 0})

	res, err := hybridSearch(ctx, store, idx, emb, hybridParams{
		ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "auto",
	})
	if err != nil {
		t.Fatalf("auto must degrade, not error: %v", err)
	}
	if res.Mode != modeLexical || !res.Degraded || res.DegradedReason == "" {
		t.Fatalf("model change mid-backfill must degrade auto to labeled lexical: %#v", res)
	}

	_, err = hybridSearch(ctx, store, idx, emb, hybridParams{
		ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "semantic",
	})
	var me *modeError
	if !errors.As(err, &me) {
		t.Fatalf("want *modeError, got %T: %v", err, err)
	}
	if me.Status() != 503 {
		t.Fatalf("explicit semantic during model-change backfill must be 503, got %d", me.Status())
	}
}

// TestVectorLegSoftDeleteDropsFromIndexUntilRestore pins the privacy
// contract: a soft-deleted issue leaves the mirror (and loses its vectors) at
// the next refresh, so its content is never re-sent to the embedding endpoint
// while deleted and no search — not even include_deleted — ranks it
// semantically. Restoring the issue re-mirrors and re-embeds it.
func TestVectorLegSoftDeleteDropsFromIndexUntilRestore(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, err := store.CreateProject(ctx, "spoke-project")
	if err != nil {
		t.Fatal(err)
	}
	iss, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: proj.ID, Title: "login race", Body: "x", Author: "a",
	})
	if err != nil {
		t.Fatal(err)
	}

	idx := openTestVectorIndex(t)
	activateFixedGeneration(ctx, t, store, idx)

	if _, _, _, err := store.SoftDeleteIssue(ctx, iss.ID, "a", ""); err != nil {
		t.Fatal(err)
	}

	emb := fixedVectorEmbedClient(t, []float32{1, 0, 0, 0})

	// Before any mirror refresh the stale vectors still exist in the index;
	// hydration must enforce the contract per request — the vector leg serves
	// live issues only, even for include_deleted searches.
	res, err := hybridSearch(ctx, store, idx, emb, hybridParams{
		ProjectID: proj.ID, Query: "login race", Limit: 10, Requested: "semantic",
		IncludeDeleted: true,
	})
	if err != nil {
		t.Fatalf("hybridSearch include_deleted pre-refresh: %v", err)
	}
	if len(res.Hits) != 0 {
		t.Fatalf("vector leg must not rank a soft-deleted issue even before the mirror refresh, got %#v", res.Hits)
	}

	// Reconcile after the soft delete: the mirror row and its vectors must be
	// removed so deleted content cannot flow to the embedding endpoint on a
	// later rebuild.
	activateFixedGeneration(ctx, t, store, idx)

	res, err = hybridSearch(ctx, store, idx, emb, hybridParams{
		ProjectID: proj.ID, Query: "login race", Limit: 10, Requested: "semantic",
		IncludeDeleted: true,
	})
	if err != nil {
		t.Fatalf("hybridSearch include_deleted: %v", err)
	}
	if len(res.Hits) != 0 {
		t.Fatalf("soft-deleted issue must leave the vector index at the next refresh, got %#v", res.Hits)
	}

	// Restore: the issue rejoins the mirror and is re-embedded, so semantic
	// recall resumes.
	if _, _, _, err := store.RestoreIssue(ctx, iss.ID, "a"); err != nil {
		t.Fatal(err)
	}
	activateFixedGeneration(ctx, t, store, idx)

	res, err = hybridSearch(ctx, store, idx, emb, hybridParams{
		ProjectID: proj.ID, Query: "login race", Limit: 10, Requested: "semantic",
	})
	if err != nil {
		t.Fatalf("hybridSearch after restore: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Issue.UID != iss.UID {
		t.Fatalf("restored issue must regain semantic recall, got %#v", res.Hits)
	}
}

// TestVectorLegDeepRetryBeatsCrossProjectStarvation pins the bounded depth
// retry: the KNN index is daemon-global, so more than fetchCap higher-scoring
// chunks from another project can fill the entire first batch and starve the
// requested project. When the first batch comes back full and yields fewer
// in-project hits than wanted, one deeper query (knnDeepLimit) must recover
// the requested project's match.
func TestVectorLegDeepRetryBeatsCrossProjectStarvation(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	projA, err := store.CreateProject(ctx, "spoke-project-a")
	if err != nil {
		t.Fatal(err)
	}
	projB, err := store.CreateProject(ctx, "spoke-project-b")
	if err != nil {
		t.Fatal(err)
	}

	target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: projA.ID, Title: "target login race", Body: "x", Author: "a",
	})
	if err != nil {
		t.Fatal(err)
	}
	// fetchCap+1 distractors in project B whose vectors score above the
	// target for the query vector, so the first KNN batch holds only them.
	for i := range fetchCap + 1 {
		if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: projB.ID, Title: fmt.Sprintf("distractor %d", i), Body: "x", Author: "a",
		}); err != nil {
			t.Fatal(err)
		}
	}

	idx := openTestVectorIndex(t)
	// Distractor content lands on the query axis (cosine 1.0); the target is
	// off-axis but above the floor (cosine 0.6).
	fill := mappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
		if strings.HasPrefix(text, "distractor") {
			return []float32{1, 0, 0, 0}
		}
		return []float32{0.6, 0.8, 0, 0}
	})
	fillGeneration(ctx, t, store, idx, fill)

	emb := fixedVectorEmbedClient(t, []float32{1, 0, 0, 0})
	res, err := hybridSearch(ctx, store, idx, emb, hybridParams{
		ProjectID: projA.ID, Query: "login race", Limit: 10, Requested: "semantic",
	})
	if err != nil {
		t.Fatalf("hybridSearch: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Issue.UID != target.UID {
		t.Fatalf("project A's issue must survive %d higher-scoring cross-project chunks, got %#v",
			fetchCap+1, res.Hits)
	}
}

// TestVectorLegUnavailableDegradesInAutoAndFailsExplicit covers two ways the
// vector leg can be unavailable at request time. A nil idx (sidecar failed to
// open) makes hybridSearch treat semantic/hybrid as unconfigured — identical
// to a nil Embedder, per configured := emb != nil && idx != nil — so auto
// silently stays plain lexical (not degraded: there was never a leg to fail)
// and an explicit request is the existing 400 "not configured" error. An idx
// that is open but has no active generation yet (cold start mid-backfill) is
// a different case: the leg is configured and attempted, but runVectorLeg
// itself fails, so auto degrades with a reason and an explicit request gets a
// 503.
func TestVectorLegUnavailableDegradesInAutoAndFailsExplicit(t *testing.T) {
	ctx := t.Context()

	t.Run("nil index is treated as unconfigured", func(t *testing.T) {
		store := newReconcilerTestStore(t)
		proj, _ := store.CreateProject(ctx, "spoke-project")
		if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: proj.ID, Title: "login race", Body: "x", Author: "a",
		}); err != nil {
			t.Fatal(err)
		}
		emb := fixedVectorEmbedClient(t, []float32{1, 0, 0, 0})

		res, err := hybridSearch(ctx, store, nil /*idx*/, emb, hybridParams{
			ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "auto",
		})
		if err != nil {
			t.Fatalf("auto must not error when idx is nil: %v", err)
		}
		if res.Mode != modeLexical || res.Degraded {
			t.Fatalf("nil idx should look unconfigured, not degraded: %#v", res)
		}

		_, err = hybridSearch(ctx, store, nil /*idx*/, emb, hybridParams{
			ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "semantic",
		})
		var me *modeError
		if !errors.As(err, &me) {
			t.Fatalf("want *modeError, got %T: %v", err, err)
		}
		if me.Status() != 400 {
			t.Fatalf("nil idx explicit semantic should be 400 (unconfigured), got %d", me.Status())
		}
	})

	t.Run("no active generation degrades auto and fails explicit", func(t *testing.T) {
		store := newReconcilerTestStore(t)
		proj, _ := store.CreateProject(ctx, "spoke-project")
		if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: proj.ID, Title: "login race", Body: "x", Author: "a",
		}); err != nil {
			t.Fatal(err)
		}
		// Open but never filled: ActiveGeneration reports ok=false, the cold
		// start / mid-backfill state.
		idx := openTestVectorIndex(t)
		emb := fixedVectorEmbedClient(t, []float32{1, 0, 0, 0})

		res, err := hybridSearch(ctx, store, idx, emb, hybridParams{
			ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "auto",
		})
		if err != nil {
			t.Fatalf("auto must degrade, not error: %v", err)
		}
		if res.Mode != modeLexical || !res.Degraded {
			t.Fatalf("no active generation should degrade to labeled lexical: %#v", res)
		}
		if res.DegradedReason == "" {
			t.Fatal("degraded result must carry a reason")
		}
		if len(res.Hits) != 1 {
			t.Fatalf("degraded lexical must still return the FTS hit, got %d", len(res.Hits))
		}

		_, err = hybridSearch(ctx, store, idx, emb, hybridParams{
			ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "semantic",
		})
		var me *modeError
		if !errors.As(err, &me) {
			t.Fatalf("want *modeError, got %T: %v", err, err)
		}
		if me.Status() != 503 {
			t.Fatalf("no active generation under explicit mode should be 503, got %d", me.Status())
		}
	})
}

// hitTitles summarizes candidates for failure messages: the label-filter
// fixtures run to hundreds of issues, where dumping whole candidate structs
// buries the one fact a reader needs.
func hitTitles(hits []db.SearchCandidate) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.Issue.Title)
	}
	return out
}

// TestHybridSearchLabelFilterAppliesToBothLegs pins that a label filter binds
// the whole request rather than one leg. The unlabeled issue matches the query
// lexically (same title terms) and semantically (same vector axis), so it can
// only be absent from a hybrid response if the FTS predicate and the vector
// leg's own check both applied.
func TestHybridSearchLabelFilterAppliesToBothLegs(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, err := store.CreateProject(ctx, "spoke-project")
	if err != nil {
		t.Fatal(err)
	}
	labeled, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: proj.ID, Title: "login race in the session handler", Body: "x", Author: "a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddLabel(ctx, labeled.ID, "bug", "a"); err != nil {
		t.Fatal(err)
	}
	unlabeled, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: proj.ID, Title: "login race in the cookie handler", Body: "x", Author: "a",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Labeled but off-topic: proves the filter narrows the query's matches
	// rather than widening the response to every labeled issue.
	offTopic, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: proj.ID, Title: "checkout rounding drift", Body: "x", Author: "a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddLabel(ctx, offTopic.ID, "bug", "a"); err != nil {
		t.Fatal(err)
	}

	idx := openTestVectorIndex(t)
	// Login content sits on the query axis; the off-topic issue is orthogonal
	// to it and falls under the cosine floor.
	emb := mappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
		if strings.Contains(text, "login") {
			return []float32{1, 0, 0, 0}
		}
		return []float32{0, 1, 0, 0}
	})
	fillGeneration(ctx, t, store, idx, emb)

	res, err := hybridSearch(ctx, store, idx, emb, hybridParams{
		ProjectID: proj.ID, Query: "login race", Limit: 10, Requested: "hybrid",
		Labels: []string{"bug"},
	})
	if err != nil {
		t.Fatalf("hybridSearch: %v", err)
	}
	if res.Mode != modeHybrid {
		t.Fatalf("explicit hybrid must run as hybrid, got %q", res.Mode)
	}
	if res.Degraded {
		t.Fatalf("a corpus this far inside the candidate ceiling has nothing to degrade: %q", res.DegradedReason)
	}
	if len(res.Hits) != 1 || res.Hits[0].Issue.UID != labeled.UID {
		t.Fatalf("want only the labeled issue %q, got %q", labeled.Title, hitTitles(res.Hits))
	}
	// Both legs matched the surviving issue, so both legs also ran their own
	// filter against the unlabeled one.
	if !slices.Contains(res.Hits[0].MatchedIn, "semantic") {
		t.Fatalf("matched_in = %v, want the vector leg to have contributed", res.Hits[0].MatchedIn)
	}
	if !slices.Contains(res.Hits[0].MatchedIn, "title") {
		t.Fatalf("matched_in = %v, want the lexical leg to have contributed", res.Hits[0].MatchedIn)
	}
	for _, h := range res.Hits {
		if h.Issue.UID == unlabeled.UID {
			t.Fatalf("unlabeled issue %q leaked through a label-filtered search", unlabeled.Title)
		}
	}
}

// TestSemanticSearchLabelANDAndExclusion covers the vector leg's filter
// semantics: Labels is an AND across every value, ExcludeLabels removes any
// issue carrying one, and both compare case-insensitively against the stored
// canonical labels. Every fixture shares one vector, so labels are the only
// thing separating them.
func TestSemanticSearchLabelANDAndExclusion(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, err := store.CreateProject(ctx, "spoke-project")
	if err != nil {
		t.Fatal(err)
	}
	create := func(title string, labels ...string) db.Issue {
		t.Helper()
		iss, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: proj.ID, Title: title, Body: "x", Author: "a",
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range labels {
			if _, err := store.AddLabel(ctx, iss.ID, l, "a"); err != nil {
				t.Fatal(err)
			}
		}
		return iss
	}
	both := create("login race retry storm", "bug", "urgent")
	bugOnly := create("login race in the session handler", "bug")
	create("login race on the cookie path", "urgent")

	idx := openTestVectorIndex(t)
	activateFixedGeneration(ctx, t, store, idx)
	emb := fixedVectorEmbedClient(t, []float32{1, 0, 0, 0})

	res, err := hybridSearch(ctx, store, idx, emb, hybridParams{
		ProjectID: proj.ID, Query: "login race", Limit: 10, Requested: "semantic",
		Labels: []string{"bug", "urgent"},
	})
	if err != nil {
		t.Fatalf("hybridSearch AND: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Issue.UID != both.UID {
		t.Fatalf("multiple labels must AND to the doubly-labeled issue %q, got %q", both.Title, hitTitles(res.Hits))
	}

	// Mixed case on both filters: stored labels are canonical lowercase, so
	// the request's values are what has to be folded.
	res, err = hybridSearch(ctx, store, idx, emb, hybridParams{
		ProjectID: proj.ID, Query: "login race", Limit: 10, Requested: "semantic",
		Labels: []string{"Bug"}, ExcludeLabels: []string{"URGENT"},
	})
	if err != nil {
		t.Fatalf("hybridSearch exclusion: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Issue.UID != bugOnly.UID {
		t.Fatalf("excluding urgent must leave only %q, got %q", bugOnly.Title, hitTitles(res.Hits))
	}
}

type labelsByIssuesCountingStore struct {
	db.Storage
	calls        int
	issueBatches [][]string
}

func (s *labelsByIssuesCountingStore) IssuesByUIDs(ctx context.Context, uids []string, include db.IncludeDeleted) (map[string]db.Issue, error) {
	s.issueBatches = append(s.issueBatches, slices.Clone(uids))
	return s.Storage.IssuesByUIDs(ctx, uids, include)
}

func (s *labelsByIssuesCountingStore) LabelsByIssues(ctx context.Context, projectID int64, issueIDs []int64) (map[int64][]string, error) {
	s.calls++
	return s.Storage.LabelsByIssues(ctx, projectID, issueIDs)
}

func TestSemanticSearchHydratesLabelsOncePerCandidateBatch(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, err := store.CreateProject(ctx, "spoke-project")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		iss, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: proj.ID, Title: fmt.Sprintf("login race %d", i), Body: "x", Author: "a",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.AddLabel(ctx, iss.ID, "bug", "a"); err != nil {
			t.Fatal(err)
		}
	}

	idx := openTestVectorIndex(t)
	activateFixedGeneration(ctx, t, store, idx)
	counting := &labelsByIssuesCountingStore{Storage: store}
	_, err = hybridSearch(ctx, counting, idx, fixedVectorEmbedClient(t, []float32{1, 0, 0, 0}), hybridParams{
		ProjectID: proj.ID, Query: "login race", Limit: 10, Requested: "semantic",
		Labels: []string{"bug"},
	})
	if err != nil {
		t.Fatalf("hybridSearch: %v", err)
	}
	if counting.calls != 1 {
		t.Fatalf("LabelsByIssues calls = %d, want one bulk hydration for the candidate batch", counting.calls)
	}
}

// TestVectorLegLabelFilterUsesDeepRetry pins that the bounded depth retry
// serves label filters too: fetchCap unlabeled chunks can fill the entire
// first KNN batch, and the one labeled match only surfaces because the leg
// re-queries at knnDeepLimit. The index holds fewer chunks than that ceiling,
// so the short result is exact and must not be flagged degraded.
func TestVectorLegLabelFilterUsesDeepRetry(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, err := store.CreateProject(ctx, "spoke-project")
	if err != nil {
		t.Fatal(err)
	}
	target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: proj.ID, Title: "target login race", Body: "x", Author: "a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddLabel(ctx, target.ID, "bug", "a"); err != nil {
		t.Fatal(err)
	}
	// fetchCap+1 unlabeled issues whose vectors outscore the target, so the
	// first batch holds only issues the label filter drops.
	for i := range fetchCap + 1 {
		if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: proj.ID, Title: fmt.Sprintf("distractor %d", i), Body: "x", Author: "a",
		}); err != nil {
			t.Fatal(err)
		}
	}

	idx := openTestVectorIndex(t)
	fillGeneration(ctx, t, store, idx, labelAxisEmbedClient(t))

	emb := fixedVectorEmbedClient(t, []float32{1, 0, 0, 0})
	res, err := hybridSearch(ctx, store, idx, emb, hybridParams{
		ProjectID: proj.ID, Query: "login race", Limit: 10, Requested: "semantic",
		Labels: []string{"bug"},
	})
	if err != nil {
		t.Fatalf("hybridSearch: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Issue.UID != target.UID {
		t.Fatalf("the labeled issue must survive %d higher-scoring unlabeled chunks, got %q",
			fetchCap+1, hitTitles(res.Hits))
	}
	if res.Degraded {
		t.Fatalf("a deep batch the index could not fill means exact results, not a degrade: %q", res.DegradedReason)
	}
}

// TestVectorLegLabelFilterRetriesPastStaleInitialSQLiteWindow pins the raw
// fetchCap boundary used by SQLite vec0. A stale vector still occupies a raw
// KNN slot even though the freshness join removes it from returned hits, so
// the retry decision cannot rely on len(hits) alone.
func TestVectorLegLabelFilterRetriesPastStaleInitialSQLiteWindow(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, err := store.CreateProject(ctx, "spoke-project")
	if err != nil {
		t.Fatal(err)
	}
	target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: proj.ID, Title: "target login race", Body: "x", Author: "a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddLabel(ctx, target.ID, "bug", "a"); err != nil {
		t.Fatal(err)
	}
	stale, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: proj.ID, Title: "stale candidate", Body: "x", Author: "a",
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := range fetchCap - 1 {
		if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: proj.ID, Title: fmt.Sprintf("distractor %d", i), Body: "x", Author: "a",
		}); err != nil {
			t.Fatal(err)
		}
	}

	idx := openTestVectorIndex(t)
	fillGeneration(ctx, t, store, idx, mappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
		switch {
		case strings.HasPrefix(text, "stale"):
			return []float32{0.95, 0.31225, 0, 0}
		case strings.HasPrefix(text, "distractor"):
			return []float32{0.9, 0.43589, 0, 0}
		case strings.HasPrefix(text, "target"):
			return []float32{0.6, 0.8, 0, 0}
		default:
			return []float32{1, 0, 0, 0}
		}
	}))

	updatedTitle := "edited candidate"
	if _, _, changed, err := store.EditIssue(ctx, db.EditIssueParams{
		IssueID: stale.ID, Title: &updatedTitle, Actor: "a",
	}); err != nil {
		t.Fatal(err)
	} else if !changed {
		t.Fatal("fixture edit must advance the stale issue's content revision")
	}
	if _, err := idx.RefreshMirror(ctx, store, nil); err != nil {
		t.Fatal(err)
	}

	res, err := hybridSearch(ctx, store, idx, fixedVectorEmbedClient(t, []float32{1, 0, 0, 0}), hybridParams{
		ProjectID: proj.ID, Query: "semantic query", Limit: 10, Requested: "semantic",
		Labels: []string{"bug"},
	})
	if err != nil {
		t.Fatalf("hybridSearch: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Issue.UID != target.UID {
		t.Fatalf("stale initial-window vector must not hide labeled issue %q beyond fetchCap, got %q",
			target.Title, hitTitles(res.Hits))
	}
}

func TestSearchLabelCeilingRequiresRelevantProbeCandidate(t *testing.T) {
	tests := []struct {
		name            string
		irrelevantCount int
		irrelevantVec   []float32
	}{
		{
			name:            "exactly the deep limit",
			irrelevantCount: knnDeepLimit - ceilingSurvivors,
			irrelevantVec:   []float32{0.9, 0.43589, 0, 0},
		},
		{
			name:            "probe falls below cosine floor",
			irrelevantCount: knnDeepLimit + 1,
			irrelevantVec:   []float32{0.2, 0.9799, 0, 0},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			store := newReconcilerTestStore(t)
			proj, err := store.CreateProject(ctx, "spoke-project")
			if err != nil {
				t.Fatal(err)
			}
			for i := range ceilingSurvivors {
				iss, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: proj.ID, Title: fmt.Sprintf("relevant candidate %d", i), Body: "x", Author: "a",
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.AddLabel(ctx, iss.ID, "bug", "a"); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < tt.irrelevantCount; i++ {
				if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: proj.ID, Title: fmt.Sprintf("irrelevant candidate %d", i), Body: "x", Author: "a",
				}); err != nil {
					t.Fatal(err)
				}
			}

			idx := openTestVectorIndex(t)
			fillGeneration(ctx, t, store, idx, mappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
				if strings.HasPrefix(text, "irrelevant") {
					return tt.irrelevantVec
				}
				return []float32{1, 0, 0, 0}
			}))

			res, err := hybridSearch(ctx, store, idx, fixedVectorEmbedClient(t, []float32{1, 0, 0, 0}), hybridParams{
				ProjectID: proj.ID, Query: "semantic query", Limit: 10, Requested: "semantic",
				Labels: []string{"bug"},
			})
			if err != nil {
				t.Fatalf("a deep batch with no relevant unseen candidate must be exact: %v", err)
			}
			if res.Degraded {
				t.Fatalf("exact semantic results must not degrade: %q", res.DegradedReason)
			}
			if len(res.Hits) != ceilingSurvivors {
				t.Fatalf("hits = %d, want %d relevant labeled candidates", len(res.Hits), ceilingSurvivors)
			}
		})
	}
}

// labelAxisEmbedClient ranks issues by title prefix rather than content, in
// three tiers of the query axis: "distractor" issues sit just below it (cosine
// 0.9), "target" issues far below it but still above the cosine floor (0.6),
// and everything else — the query text included — exactly on it (1.0). Fixing
// the tiers this way keeps KNN order independent of how equal scores are
// broken, which matters once a fixture runs to a thousand chunks.
func labelAxisEmbedClient(t *testing.T) *embedding.Client {
	t.Helper()
	return mappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
		switch {
		case strings.HasPrefix(text, "distractor"):
			return []float32{0.9, 0.43589, 0, 0}
		case strings.HasPrefix(text, "target"):
			return []float32{0.6, 0.8, 0, 0}
		default:
			return []float32{1, 0, 0, 0}
		}
	})
}

// ceilingSurvivors is how many labeled issues the ceiling corpus keeps inside
// the candidate ceiling: enough to fill a small limit, too few for a large one.
const ceilingSurvivors = 3

// seedLabelCeilingCorpus creates the shape a label-filtered deep retry cannot
// see past: knnDeepLimit unlabeled distractors, ceilingSurvivors labeled issues
// ranked above them, and one labeled issue ranked below them and so pushed off
// the end of the ceiling. It returns that unreachable issue. Filling the
// generation is left to the caller, which may still be seeding other projects.
func seedLabelCeilingCorpus(ctx context.Context, t *testing.T, store db.Storage, projectID int64) db.Issue {
	t.Helper()
	label := func(iss db.Issue) {
		t.Helper()
		if _, err := store.AddLabel(ctx, iss.ID, "bug", "a"); err != nil {
			t.Fatal(err)
		}
	}
	create := func(title string) db.Issue {
		t.Helper()
		iss, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: projectID, Title: title, Body: "x", Author: "a",
		})
		if err != nil {
			t.Fatal(err)
		}
		return iss
	}
	for i := range ceilingSurvivors {
		label(create(fmt.Sprintf("labeled login race %d", i)))
	}
	for i := range knnDeepLimit {
		create(fmt.Sprintf("distractor %d", i))
	}
	beyond := create("target semantic-only candidate")
	label(beyond)
	return beyond
}

// TestSearchLabelCeilingHonorsModeStrictness pins the split between explicit
// modes, which fail when the bounded semantic leg cannot prove completeness,
// and auto mode, which may return the reachable hits with a degraded signal.
func TestSearchLabelCeilingHonorsModeStrictness(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, err := store.CreateProject(ctx, "spoke-project")
	if err != nil {
		t.Fatal(err)
	}
	beyond := seedLabelCeilingCorpus(ctx, t, store, proj.ID)
	idx := openTestVectorIndex(t)
	fillGeneration(ctx, t, store, idx, labelAxisEmbedClient(t))
	emb := fixedVectorEmbedClient(t, []float32{1, 0, 0, 0})

	for _, requested := range []string{"semantic", "hybrid"} {
		_, err := hybridSearch(ctx, store, idx, emb, hybridParams{
			ProjectID: proj.ID, Query: "login race", Limit: 10, Requested: requested,
			Labels: []string{"bug"},
		})
		if err == nil {
			t.Fatalf("explicit %s must fail when label filtering exhausts the semantic candidate ceiling", requested)
		}
		var me *modeError
		if !errors.As(err, &me) {
			t.Fatalf("explicit %s error = %T, want *modeError", requested, err)
		}
		if me.Status() != http.StatusServiceUnavailable {
			t.Fatalf("explicit %s status = %d, want 503", requested, me.Status())
		}
	}

	res, err := hybridSearch(ctx, store, idx, emb, hybridParams{
		ProjectID: proj.ID, Query: "login race", Limit: 10, Requested: "auto",
		Labels: []string{"bug"},
	})
	if err != nil {
		t.Fatalf("auto search must report bounded incompleteness as a degraded response: %v", err)
	}
	if res.Mode != modeHybrid {
		t.Fatalf("mode = %q, want auto-resolved hybrid", res.Mode)
	}
	if !res.Degraded {
		t.Fatalf("auto search must report filters that consume the candidate ceiling, got %d hits and no signal", len(res.Hits))
	}
	const want = "search filters exhausted the semantic candidate ceiling; semantic results may be incomplete"
	if res.DegradedReason != want {
		t.Fatalf("degraded reason = %q, want %q", res.DegradedReason, want)
	}
	// The signal reports incompleteness, not emptiness: the reachable matches
	// are returned, and the one ranked past the ceiling is what is missing.
	if len(res.Hits) != ceilingSurvivors {
		t.Fatalf("want the %d reachable labeled issues, got %q", ceilingSurvivors, hitTitles(res.Hits))
	}
	for _, h := range res.Hits {
		if h.Issue.UID == beyond.UID {
			t.Fatalf("fixture is wrong: %q must rank beyond the ceiling for this test to mean anything", beyond.Title)
		}
	}

	// Same exhausted ceiling, but the survivors already fill the limit: the
	// caller's page is complete, so there is nothing to report.
	res, err = hybridSearch(ctx, store, idx, emb, hybridParams{
		ProjectID: proj.ID, Query: "login race", Limit: ceilingSurvivors - 1, Requested: "semantic",
		Labels: []string{"bug"},
	})
	if err != nil {
		t.Fatalf("hybridSearch at a filled limit: %v", err)
	}
	if res.Degraded {
		t.Fatalf("a limit the survivors fill is not incomplete, got %q", res.DegradedReason)
	}
	if len(res.Hits) != ceilingSurvivors-1 {
		t.Fatalf("want a full page of %d hits, got %q", ceilingSurvivors-1, hitTitles(res.Hits))
	}
}

func TestSearchEndpointReturnsAvailablePageAtCandidateCeiling(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	seedLabelCeilingCorpus(ctx, t, store, project.ID)

	idx := openTestVectorIndex(t)
	fillGeneration(ctx, t, store, idx, labelAxisEmbedClient(t))
	srv := NewServer(ServerConfig{DB: store, VectorIndex: idx, Embedder: fixedVectorEmbedClient(t, []float32{1, 0, 0, 0})})
	server := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		server.Close()
		_ = srv.Close()
	})
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("%s/api/v1/projects/%d/search?q=login+race&mode=semantic&limit=%d&label=bug", server.URL, project.ID, ceilingSurvivors), nil)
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
	require.Equal(t, filterCeilingReason, got.DegradedReason)
	require.Empty(t, got.NextCursor, "only lexical oldest search supports continuation cursors")
	require.Len(t, got.Results, ceilingSurvivors)
	for _, result := range got.Results {
		require.Contains(t, result.Issue.Title, "labeled login race")
	}
}

func TestSearchEndpointHybridHonorsRequestedLimitAboveCandidateCap(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)

	const perLeg = 150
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

	idx := openTestVectorIndex(t)
	emb := mappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
		if text == "hybridresultneedle" {
			return []float32{1, 0, 0, 0}
		}
		if strings.Contains(text, "hybridresultneedle") {
			return []float32{0, 1, 0, 0}
		}
		return []float32{1, 0, 0, 0}
	})
	fillGeneration(ctx, t, store, idx, emb)

	srv := NewServer(ServerConfig{DB: store, VectorIndex: idx, Embedder: emb})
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

func TestSearchLabelCeilingProbeSurvivesStaleSQLiteVector(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, err := store.CreateProject(ctx, "spoke-project")
	if err != nil {
		t.Fatal(err)
	}
	seedLabelCeilingCorpus(ctx, t, store, proj.ID)
	stale, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: proj.ID, Title: "stale candidate", Body: "x", Author: "a",
	})
	if err != nil {
		t.Fatal(err)
	}

	idx := openTestVectorIndex(t)
	fillGeneration(ctx, t, store, idx, mappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
		switch {
		case strings.HasPrefix(text, "stale"):
			return []float32{0.85, 0.52678, 0, 0}
		case strings.HasPrefix(text, "distractor"):
			var i int
			if n, _ := fmt.Sscanf(text, "distractor %d", &i); n == 1 && i < fetchCap {
				return []float32{0.9, 0.43589, 0, 0}
			}
			return []float32{0.8, 0.6, 0, 0}
		case strings.HasPrefix(text, "target"):
			return []float32{0.6, 0.8, 0, 0}
		default:
			return []float32{1, 0, 0, 0}
		}
	}))

	updatedTitle := "edited candidate"
	if _, _, changed, err := store.EditIssue(ctx, db.EditIssueParams{
		IssueID: stale.ID, Title: &updatedTitle, Actor: "a",
	}); err != nil {
		t.Fatal(err)
	} else if !changed {
		t.Fatal("fixture edit must advance the stale issue's content revision")
	}
	if _, err := idx.RefreshMirror(ctx, store, nil); err != nil {
		t.Fatal(err)
	}

	_, err = hybridSearch(ctx, store, idx, fixedVectorEmbedClient(t, []float32{1, 0, 0, 0}), hybridParams{
		ProjectID: proj.ID, Query: "semantic query", Limit: 10, Requested: "semantic",
		Labels: []string{"bug"},
	})
	if err == nil {
		t.Fatal("a stale SQLite vector must not hide a relevant raw probe beyond the candidate ceiling")
	}
	var me *modeError
	if !errors.As(err, &me) || me.Status() != http.StatusServiceUnavailable {
		t.Fatalf("bounded explicit semantic error = %T %v, want 503 modeError", err, err)
	}
}

// TestUnfilteredSearchNeverSetsCeilingDegraded guards the unfiltered path over
// the very corpus that degrades a filtered search. Searching the corpus project
// fills the first batch; searching a sibling project still retrieves its own
// vector because project authorization is applied before candidate limits.
// The ceiling signal remains specific to label filters.
func TestUnfilteredSearchNeverSetsCeilingDegraded(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, err := store.CreateProject(ctx, "spoke-project-a")
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := store.CreateProject(ctx, "spoke-project-b")
	if err != nil {
		t.Fatal(err)
	}
	seedLabelCeilingCorpus(ctx, t, store, proj.ID)
	// Ranked below every distractor in the other project. Those candidates must
	// not crowd out a project-scoped search.
	if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: sibling.ID, Title: "target login race in the sibling project", Body: "x", Author: "a",
	}); err != nil {
		t.Fatal(err)
	}
	idx := openTestVectorIndex(t)
	fillGeneration(ctx, t, store, idx, labelAxisEmbedClient(t))
	emb := fixedVectorEmbedClient(t, []float32{1, 0, 0, 0})

	res, err := hybridSearch(ctx, store, idx, emb, hybridParams{
		ProjectID: proj.ID, Query: "login race", Limit: 10, Requested: "semantic",
	})
	if err != nil {
		t.Fatalf("hybridSearch: %v", err)
	}
	if res.Degraded || res.DegradedReason != "" {
		t.Fatalf("an unfiltered search must never carry the ceiling signal, got %q", res.DegradedReason)
	}
	if len(res.Hits) != 10 {
		t.Fatalf("unfiltered search should fill the limit, got %d hits", len(res.Hits))
	}

	res, err = hybridSearch(ctx, store, idx, emb, hybridParams{
		ProjectID: sibling.ID, Query: "login race", Limit: 10, Requested: "semantic",
	})
	if err != nil {
		t.Fatalf("hybridSearch from the starved project: %v", err)
	}
	if res.Degraded || res.DegradedReason != "" {
		t.Fatalf("cross-project starvation is not a label-filter degrade, got %q", res.DegradedReason)
	}
	if len(res.Hits) != 1 || res.Hits[0].Issue.Title != "target login race in the sibling project" {
		t.Fatalf("project-scoped candidates must retrieve the sibling issue, got %q", hitTitles(res.Hits))
	}
}

func TestCommentEmbeddingSearch(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	idx := openTestVectorIndex(t)
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	other, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	create := func(id int64, title string, comments ...string) db.Issue {
		t.Helper()
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: id, Title: title, Author: "tester"})
		require.NoError(t, err)
		for _, body := range comments {
			_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: body})
			require.NoError(t, err)
		}
		return issue
	}
	issue := create(project.ID, "network behavior", "use exponential backoff", "retry later")
	otherIssue := create(other.ID, "elsewhere", "use exponential backoff")
	emb := mappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
		switch text {
		case "reconnect storm":
			return []float32{1, 0, 0, 0}
		case "use exponential backoff":
			return []float32{.8, .6, 0, 0}
		case "retry later":
			return []float32{.6, .8, 0, 0}
		}
		return []float32{0, 1, 0, 0}
	})
	cfg := config.EmbeddingsConfig{Comments: true}
	r := NewConfiguredEmbeddingReconciler(store, idx, emb, cfg, EventPublisher{}, nil, nil, nil, nil, nil)
	require.NoError(t, r.reconcileOnce(ctx))
	p := hybridParams{ProjectID: project.ID, Query: "reconnect storm", Limit: 10}
	for _, mode := range []string{"semantic", "hybrid"} {
		p.Requested = mode
		counting := &labelsByIssuesCountingStore{Storage: store}
		res, err := hybridSearch(ctx, counting, idx, emb, p)
		require.NoError(t, err)
		require.Equal(t, [][]string{{issue.UID}}, counting.issueBatches)
		require.Len(t, res.Hits, 1)
		require.Equal(t, issue.UID, res.Hits[0].Issue.UID)
		require.Equal(t, []string{"semantic"}, res.Hits[0].MatchedIn)
		if mode == "semantic" {
			require.InDelta(t, .8, res.Hits[0].Score, .001)
		}
	}
	// UI meaning search passes its candidate IDs directly to the vector leg.
	p.AllowedIssueIDs = []int64{otherIssue.ID}
	hits, _, err := searchVectorIndex(ctx, store, idx, emb.Generation().Fingerprint(), []float32{1, 0, 0, 0}, p, 10)
	require.NoError(t, err)
	require.Empty(t, hits)
}

func TestDenseCommentThreadRetriesBeforeFiltering(t *testing.T) {
	f := newUISemanticFixture(t)
	ctx := t.Context()
	dense := f.create(t, f.other.ID, "long discussion")
	target := f.create(t, f.other.ID, "decision")
	_, err := f.store.AddLabel(ctx, target.ID, "important", "tester")
	require.NoError(t, err)
	p := hybridParams{
		ProjectID: f.other.ID, Requested: "semantic", Query: uiSemanticQuery, Limit: 1,
		Labels: []string{"important"}, initialDepth: 4, deepDepth: 8,
	}
	for i := range p.initialDepth + 1 {
		id, body := dense.ID, fmt.Sprintf("Rate limit path %d", i)
		if i == p.initialDepth {
			id, body = target.ID, uiSemanticTarget
		}
		_, _, err = f.store.CreateComment(ctx, db.CreateCommentParams{IssueID: id, Author: "tester", Body: body})
		require.NoError(t, err)
	}
	f.idx.SetCommentEmbeddings(true)
	f.fill(t)
	res, err := hybridSearch(ctx, f.store, f.idx, f.emb, p)
	require.NoError(t, err)
	require.False(t, res.Degraded)
	require.Len(t, res.Hits, 1)
	require.Equal(t, target.UID, res.Hits[0].Issue.UID)
}

func TestUISnapshotSearchByCommentMeaning(t *testing.T) {
	f := newUISemanticFixture(t)
	issue := f.create(t, f.other.ID, "decision")
	_, _, err := f.store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: uiSemanticTarget})
	require.NoError(t, err)
	f.idx.SetCommentEmbeddings(true)
	f.fill(t)
	snapshot := uiSemanticServer(t, f.config())(uiWebLocal)(uiSearch("all-open", uiSemanticQuery), "")
	require.Equal(t, http.StatusOK, snapshot.status)
	require.Contains(t, snapshot.titles, issue.Title)
}

// OpenReconcilerIndexForTest opens the backend's index with a writer lease.
func OpenReconcilerIndexForTest(t *testing.T, store db.Storage) *vector.Index {
	t.Helper()
	pg, ok := store.(*pgstore.Store)
	if !ok {
		return openTestVectorIndex(t)
	}
	idx, err := vector.OpenPostgres(t.Context(), pg.DB)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, idx.Close()) })
	release, err := idx.AcquireReconcilerLease(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, release()) })
	return idx
}

// CheckCombinedVectorCeiling runs against the same backends as embedding status.
func CheckCombinedVectorCeiling(t *testing.T, store db.Storage) {
	t.Setenv("KATA_HOME", t.TempDir())
	idx := OpenReconcilerIndexForTest(t, store)
	idx.SetCommentEmbeddings(true)
	for _, source := range []string{"issue", "comment"} {
		t.Run(source, func(t *testing.T) {
			checkHiddenParent(t, store, idx, source)
		})
	}
	t.Run("exhausted comments", func(t *testing.T) {
		ctx := t.Context()
		project, err := store.CreateProject(ctx, "exact")
		require.NoError(t, err)
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "discussion", Author: "tester"})
		require.NoError(t, err)
		p := hybridParams{ProjectID: project.ID, Query: "query", Requested: "semantic", Limit: 2,
			ExcludeLabels: []string{"skip"}, initialDepth: 4, deepDepth: 8}
		for i := range p.initialDepth {
			_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: fmt.Sprintf("reply %d", i)})
			require.NoError(t, err)
		}
		emb := fixedVectorEmbedClient(t, []float32{1, 0, 0, 0})
		fillGeneration(ctx, t, store, idx, emb)
		counting := &labelsByIssuesCountingStore{Storage: store}
		res, err := hybridSearch(ctx, counting, idx, emb, p)
		require.NoError(t, err)
		require.Len(t, res.Hits, 1)
		require.Equal(t, 1, counting.calls, "no deeper window exists to hydrate")
	})
}

func checkHiddenParent(t *testing.T, store db.Storage, idx *vector.Index, source string) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, source)
	require.NoError(t, err)
	create := func(body, comment string, closed bool) db.Issue {
		t.Helper()
		// Swap the two sources to exercise the same cutoff in both directions.
		if source == "comment" {
			body, comment = comment, body
		}
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "discussion", Body: body, Author: "tester"})
		require.NoError(t, err)
		if comment != "" {
			_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: comment})
			require.NoError(t, err)
		}
		if closed {
			_, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "tester", "", nil)
			require.NoError(t, err)
		}
		return issue
	}
	// Two documents fill the deep window, leaving "query answer" as its
	// probe. The other source supplies the page and lookahead.
	p := hybridParams{
		ProjectID: project.ID, Query: "query", Requested: "semantic", Limit: 1,
		initialDepth: 4, deepDepth: 8,
	}
	const stride = embedding.RecipeSplitMaxRunes - embedding.RecipeSplitOverlap
	var dense []string
	for _, text := range []string{"x", "y"} {
		issue := create(strings.Repeat(text, p.deepDepth/2*stride), "", true)
		dense = append(dense, issue.UID)
		_, err = store.AddLabel(ctx, issue.ID, "skip", "tester")
		require.NoError(t, err)
	}
	create("query answer", "", false)
	create("", "tied", true)
	create("", "weaker", false)
	create("", "weaker", false)
	emb := mappedVectorEmbedClient(t, "example", 4, func(text string) []float32 {
		switch strings.TrimPrefix(text, embedding.EmbedText("discussion", "")) {
		case "query answer", "tied":
			return []float32{.8, .6, 0, 0}
		case "weaker":
			return []float32{.6, .8, 0, 0}
		case "":
			return []float32{0, 1, 0, 0}
		default:
			return []float32{1, 0, 0, 0}
		}
	})
	fillGeneration(ctx, t, store, idx, emb)
	res, err := hybridSearch(ctx, store, idx, emb, p)
	require.NoError(t, err)
	require.False(t, res.Degraded)
	require.Len(t, res.Hits, 1)
	require.Contains(t, dense, res.Hits[0].Issue.UID)
	short := p
	short.Limit = 6
	short.initialDepth = short.Limit // Leave room for all six parents after rollup.
	_, err = hybridSearch(ctx, store, idx, emb, short)
	var failure *modeError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, http.StatusServiceUnavailable, failure.Status())
	for _, tc := range []struct {
		name   string
		params hybridParams
	}{
		{"label tie", hybridParams{Requested: "semantic", Limit: 1, ExcludeLabels: []string{"skip"}}},
		{"lookahead tie", hybridParams{Requested: "semantic", Limit: 2, ProbeLimit: 3}},
		{"fusion", hybridParams{Requested: "hybrid", Limit: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := tc.params
			q.ProjectID, q.Query = p.ProjectID, p.Query
			q.initialDepth, q.deepDepth = p.initialDepth, p.deepDepth
			res, err := hybridSearch(t.Context(), store, idx, emb, q)
			require.NoError(t, err)
			require.Len(t, res.Hits, q.retrievalLimit())
			require.True(t, res.Degraded)
			if q.ExcludeLabels == nil {
				require.Contains(t, res.DegradedReason, "semantic candidate ceiling")
				require.NotContains(t, res.DegradedReason, "filters")
			} else {
				require.Equal(t, filterCeilingReason, res.DegradedReason)
			}
		})
	}
	for _, mode := range []string{"semantic", "hybrid", "auto"} {
		t.Run(mode, func(t *testing.T) {
			q := p
			q.Requested, q.Limit, q.Status = mode, 2, "open"
			res, err := hybridSearch(t.Context(), store, idx, emb, q)
			require.NoError(t, err)
			require.Len(t, res.Hits, 2)
			require.True(t, res.Degraded, "two weaker matches fill the page ahead of a hidden parent")
			require.Equal(t, filterCeilingReason, res.DegradedReason)
			if mode == "auto" {
				q.Limit = 3
				res, err = hybridSearch(t.Context(), store, idx, emb, q)
				require.NoError(t, err)
				require.True(t, res.Degraded)
			}
		})
	}
}
