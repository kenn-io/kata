package search

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	kitvec "go.kenn.io/kit/vector"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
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
	params := HybridParams{ProjectID: project.ID, Query: "login", Limit: 2, Requested: "semantic", Labels: []string{"bug"}, Hub: func(_ context.Context, p HybridParams, _ int) ([]api.FederationSearchHit, bool, error) {
		require.Equal(t, []string{"bug"}, p.Labels)
		return []api.FederationSearchHit{{Issue: issue, Score: 0.9}}, true, nil
	}}
	_, err = Hybrid(ctx, store, nil, nil, params)
	require.ErrorContains(t, err, FilterCeilingReason)
	params.Requested = "auto"
	result, err := Hybrid(ctx, store, nil, nil, params)
	require.NoError(t, err)
	require.True(t, result.Degraded)
	require.Equal(t, FilterCeilingReason, result.DegradedReason)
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
	params := HybridParams{ProjectID: project.ID, Query: "test", Limit: 1, Requested: "semantic", Hub: func(_ context.Context, _ HybridParams, fetch int) ([]api.FederationSearchHit, bool, error) {
		return hits[:min(fetch, len(hits))], false, nil
	}}
	result, err := Hybrid(ctx, store, nil, nil, params)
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
	params := HybridParams{ProjectID: project.ID, Query: "test", Limit: 10, Requested: "semantic", Status: "open", Hub: func(context.Context, HybridParams, int) ([]api.FederationSearchHit, bool, error) {
		return []api.FederationSearchHit{{Issue: hubCopy, Score: 0.9}, {Issue: moved, Score: 0.75}, {Issue: unpulled, Score: 0.7}}, false, nil
	}}
	result, err := Hybrid(ctx, store, nil, nil, params)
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
	result, err = Hybrid(ctx, store, nil, nil, params)
	require.NoError(t, err)
	require.Len(t, result.Hits, 3)
	require.Equal(t, live.UID, result.Hits[0].Issue.UID)
	require.Equal(t, unpulled.UID, result.Hits[2].Issue.UID)
}

func TestHybridSearchHubDeletedHitsExhaustCap(t *testing.T) {
	SetCandidateLimitsForTest(t, 20, 60)
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	project, err := store.CreateProject(ctx, "shared")
	require.NoError(t, err)
	hits := make([]api.FederationSearchHit, 0, FetchCap+1)
	for range FetchCap {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "deleted locally", Author: "tester"})
		require.NoError(t, err)
		_, _, _, err = store.SoftDeleteIssue(ctx, issue.ID, "tester", "")
		require.NoError(t, err)
		hits = append(hits, api.FederationSearchHit{Issue: issue, Score: 0.9})
	}
	live, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "live issue", Author: "tester"})
	require.NoError(t, err)
	hits = append(hits, api.FederationSearchHit{Issue: live, Score: 0.8})
	params := HybridParams{ProjectID: project.ID, Query: "test", Limit: 1, Requested: "semantic", Hub: func(_ context.Context, _ HybridParams, fetch int) ([]api.FederationSearchHit, bool, error) {
		return hits[:min(fetch, len(hits))], false, nil
	}}
	_, err = Hybrid(ctx, store, nil, nil, params)
	require.ErrorContains(t, err, FilterCeilingReason)
	var modeErr *ModeError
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
	params := HybridParams{ProjectID: project.ID, Query: "local", Limit: 10, Requested: "hybrid", Hub: func(context.Context, HybridParams, int) ([]api.FederationSearchHit, bool, error) {
		return []api.FederationSearchHit{{Issue: hubCopy, Score: 0.9}}, false, nil
	}}
	result, err := Hybrid(ctx, store, nil, nil, params)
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
	params := HybridParams{ProjectID: project.ID, Query: "zebra", Limit: 10, Requested: "auto", HubMode: &mode, Hub: func(context.Context, HybridParams, int) ([]api.FederationSearchHit, bool, error) {
		return []api.FederationSearchHit{{Issue: hubCopy, Score: 0.8}, {Issue: remote, Score: 0.7}, {Issue: localHubCopy, Score: 0.6}}, false, nil
	}}
	result, err := Hybrid(ctx, store, nil, nil, params)
	require.NoError(t, err)
	require.Equal(t, ModeLexical, result.Mode)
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

	res, err := Hybrid(ctx, store, nil /*idx*/, nil /*embedder*/, HybridParams{
		ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Mode != ModeLexical || res.Degraded {
		t.Fatalf("unconfigured should be lexical, not degraded: %#v", res)
	}
	if len(res.Hits) != 1 {
		t.Fatalf("expected the lexical hit to survive, got %d", len(res.Hits))
	}
}

// activateFixedGeneration runs a reconciler cycle with a fixed-vector
// embedding client (model "m", the same generation fingerprint as
// FixedVectorEmbedClient) so idx has an active generation containing every
// issue currently in store. Tests that need a populated sidecar call this
// once after creating their fixtures.
func activateFixedGeneration(ctx context.Context, t *testing.T, store db.Storage, idx *vector.Index) {
	t.Helper()
	fillGeneration(ctx, t, store, idx, daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0}))
}

// fillGeneration runs one reconciler cycle with emb, filling and activating
// its generation.
func fillGeneration(ctx context.Context, t *testing.T, store db.Storage, idx *vector.Index, emb embedder) {
	t.Helper()
	r := NewReconciler(store, idx, emb, ReconcilerConfig{BatchSize: 64})
	if err := r.ReconcileOnce(ctx); err != nil {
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
	idx := daemontest.OpenTestVectorIndex(t)
	activateFixedGeneration(ctx, t, store, idx)

	res, err := Hybrid(ctx, store, idx, daemontest.FailingEmbedClient(t, http.StatusServiceUnavailable), HybridParams{
		ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "auto",
	})
	if err != nil {
		t.Fatalf("auto must degrade, not error: %v", err)
	}
	if res.Mode != ModeLexical || !res.Degraded {
		t.Fatalf("auto with a failing embedder should degrade to labeled lexical: %#v", res)
	}
	if res.DegradedReason == "" {
		t.Fatal("degraded result must carry a reason")
	}
	if len(res.Hits) != 1 {
		t.Fatalf("degraded lexical must still return the FTS hit, got %d", len(res.Hits))
	}
}

func TestHybridSearchModelUnavailable(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, _ := store.CreateProject(ctx, "spoke-project")
	if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: proj.ID, Title: "login race", Body: "x", Author: "a"}); err != nil {
		t.Fatal(err)
	}
	idx := daemontest.OpenTestVectorIndex(t)
	emb, err := embedding.New(embedding.Config{Model: "m", Dims: 2, Restore: func(context.Context) error { return errors.New("download failed") }, Endpoint: func(context.Context) (string, error) { return "", embedding.ErrModelMissing }})
	require.NoError(t, err)
	params := HybridParams{ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "hybrid"}
	require.Error(t, emb.Restore(ctx))
	res, err := Hybrid(ctx, store, idx, emb, params)
	require.NoError(t, err)
	require.Contains(t, res.DegradedReason, "download failed")
	key := emb.Generation().Fingerprint()
	require.NoError(t, idx.EnsureBuilding(ctx, key, emb.Generation()))
	require.NoError(t, idx.CutOver(ctx, key))
	res, err = Hybrid(ctx, store, idx, emb, params)
	require.NoError(t, err)
	require.Equal(t, ModeLexical, res.Mode)
	require.Len(t, res.Hits, 1)
	require.True(t, res.Degraded)
	require.Contains(t, res.DegradedReason, "local search model isn't ready yet")
	params.Requested = "semantic"
	_, err = Hybrid(ctx, store, idx, emb, params)
	var me *ModeError
	require.ErrorAs(t, err, &me)
	require.Equal(t, 503, me.Status())
	require.ErrorContains(t, err, "local search model isn't ready yet")

	params.Requested = "hybrid"
	res, err = Hybrid(ctx, store, idx, daemontest.FailingEmbedClient(t, http.StatusServiceUnavailable), params)
	require.NoError(t, err)
	require.True(t, res.Degraded)
	require.NotContains(t, res.DegradedReason, "isn't ready yet")
	require.NotContains(t, res.DegradedReason, "backfilling")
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

			emb := daemontest.FailingEmbedClient(t, http.StatusUnauthorized)
			if tc.state == "missing" {
				emb.SetCredential(config.EmbeddingCredential{Source: "none"})
			}
			_, err = emb.Embed(ctx, []string{"seed rejected credential health"})
			require.Error(t, err)
			require.Equal(t, tc.state, emb.CredentialHealth().Credential)

			result, err := Hybrid(ctx, store, nil /*idx*/, emb, HybridParams{
				ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "auto",
			})
			require.NoError(t, err)
			require.Equal(t, ModeLexical, result.Mode)
			require.True(t, result.Degraded)
			require.Contains(t, result.DegradedReason, tc.reason)
			require.Len(t, result.Hits, 1)
			require.Equal(t, issue.ID, result.Hits[0].Issue.ID)

			for _, mode := range []string{"semantic", "hybrid"} {
				_, err = Hybrid(ctx, store, nil /*idx*/, emb, HybridParams{
					ProjectID: proj.ID, Query: "login", Limit: 10, Requested: mode,
				})
				var modeErr *ModeError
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
	idx := daemontest.OpenTestVectorIndex(t)
	activateFixedGeneration(ctx, t, store, idx)
	embedder := daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0})

	_, err = Hybrid(ctx, store, idx, embedder, HybridParams{
		ProjectID: project.ID, Query: "login", Limit: 10, Requested: "semantic",
		AllowedIssueIDs: []int64{issue.ID},
	})
	var modeErr *ModeError
	require.ErrorAs(t, err, &modeErr)
	require.Equal(t, 503, modeErr.Status())

	result, err := Hybrid(ctx, store, idx, embedder, HybridParams{
		ProjectID: project.ID, Query: "login", Limit: 10, Requested: "auto",
		AllowedIssueIDs: []int64{issue.ID},
	})
	require.NoError(t, err)
	require.Equal(t, ModeLexical, result.Mode)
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

	idx := daemontest.OpenTestVectorIndex(t)
	// Fill and activate while all three issues are still live, so all three
	// land in the sidecar's active generation.
	activateFixedGeneration(ctx, t, store, idx)

	// Soft-delete after filling: the sidecar still holds an embedding for it,
	// so only the live-row hydration in runVectorLeg can filter it out.
	if _, _, _, err := store.SoftDeleteIssue(ctx, toDeleteA.ID, "a", ""); err != nil {
		t.Fatal(err)
	}

	emb := daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0})
	res, err := Hybrid(ctx, store, idx, emb, HybridParams{
		ProjectID: projA.ID, Query: "login race", Limit: 10, Requested: "semantic",
	})
	if err != nil {
		t.Fatalf("hybridSearch: %v", err)
	}
	if res.Mode != ModeSemantic {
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
	idx := daemontest.OpenTestVectorIndex(t)
	activateFixedGeneration(ctx, t, store, idx) // active generation under model "m"

	// Same dims, different model: the configured embedder's fingerprint no
	// longer matches the active generation.
	emb := daemontest.FixedVectorEmbedClientModel(t, "m-next", []float32{1, 0, 0, 0})

	res, err := Hybrid(ctx, store, idx, emb, HybridParams{
		ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "auto",
	})
	if err != nil {
		t.Fatalf("auto must degrade, not error: %v", err)
	}
	if res.Mode != ModeLexical || !res.Degraded || res.DegradedReason == "" {
		t.Fatalf("model change mid-backfill must degrade auto to labeled lexical: %#v", res)
	}

	_, err = Hybrid(ctx, store, idx, emb, HybridParams{
		ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "semantic",
	})
	var me *ModeError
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

	idx := daemontest.OpenTestVectorIndex(t)
	activateFixedGeneration(ctx, t, store, idx)

	if _, _, _, err := store.SoftDeleteIssue(ctx, iss.ID, "a", ""); err != nil {
		t.Fatal(err)
	}

	emb := daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0})

	// Before any mirror refresh the stale vectors still exist in the index;
	// hydration must enforce the contract per request — the vector leg serves
	// live issues only, even for include_deleted searches.
	res, err := Hybrid(ctx, store, idx, emb, HybridParams{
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

	res, err = Hybrid(ctx, store, idx, emb, HybridParams{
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

	res, err = Hybrid(ctx, store, idx, emb, HybridParams{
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
// retry: the KNN index is daemon-global, so more than FetchCap higher-scoring
// chunks from another project can fill the entire first batch and starve the
// requested project. When the first batch comes back full and yields fewer
// in-project hits than wanted, one deeper query (KnnDeepLimit) must recover
// the requested project's match.
func TestVectorLegDeepRetryBeatsCrossProjectStarvation(t *testing.T) {
	SetCandidateLimitsForTest(t, 20, 60)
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
	// FetchCap+1 distractors in project B whose vectors score above the
	// target for the query vector, so the first KNN batch holds only them.
	for i := range FetchCap + 1 {
		if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: projB.ID, Title: fmt.Sprintf("distractor %d", i), Body: "x", Author: "a",
		}); err != nil {
			t.Fatal(err)
		}
	}

	idx := daemontest.OpenTestVectorIndex(t)
	// Distractor content lands on the query axis (cosine 1.0); the target is
	// off-axis but above the floor (cosine 0.6).
	fill := daemontest.MappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
		if strings.HasPrefix(text, "distractor") {
			return []float32{1, 0, 0, 0}
		}
		return []float32{0.6, 0.8, 0, 0}
	})
	fillGeneration(ctx, t, store, idx, fill)

	emb := daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0})
	res, err := Hybrid(ctx, store, idx, emb, HybridParams{
		ProjectID: projA.ID, Query: "login race", Limit: 10, Requested: "semantic",
	})
	if err != nil {
		t.Fatalf("hybridSearch: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Issue.UID != target.UID {
		t.Fatalf("project A's issue must survive %d higher-scoring cross-project chunks, got %#v",
			FetchCap+1, res.Hits)
	}
}

// TestVectorLegUnavailableDegradesInAutoAndFailsExplicit covers two ways the
// vector leg can be unavailable at request time. A nil idx (sidecar failed to
// open) makes Hybrid treat semantic/hybrid as unconfigured — identical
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
		emb := daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0})

		res, err := Hybrid(ctx, store, nil /*idx*/, emb, HybridParams{
			ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "auto",
		})
		if err != nil {
			t.Fatalf("auto must not error when idx is nil: %v", err)
		}
		if res.Mode != ModeLexical || res.Degraded {
			t.Fatalf("nil idx should look unconfigured, not degraded: %#v", res)
		}

		_, err = Hybrid(ctx, store, nil /*idx*/, emb, HybridParams{
			ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "semantic",
		})
		var me *ModeError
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
		idx := daemontest.OpenTestVectorIndex(t)
		emb := daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0})

		res, err := Hybrid(ctx, store, idx, emb, HybridParams{
			ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "auto",
		})
		if err != nil {
			t.Fatalf("auto must degrade, not error: %v", err)
		}
		if res.Mode != ModeLexical || !res.Degraded {
			t.Fatalf("no active generation should degrade to labeled lexical: %#v", res)
		}
		if res.DegradedReason == "" {
			t.Fatal("degraded result must carry a reason")
		}
		if len(res.Hits) != 1 {
			t.Fatalf("degraded lexical must still return the FTS hit, got %d", len(res.Hits))
		}

		_, err = Hybrid(ctx, store, idx, emb, HybridParams{
			ProjectID: proj.ID, Query: "login", Limit: 10, Requested: "semantic",
		})
		var me *ModeError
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

	idx := daemontest.OpenTestVectorIndex(t)
	// Login content sits on the query axis; the off-topic issue is orthogonal
	// to it and falls under the cosine floor.
	emb := daemontest.MappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
		if strings.Contains(text, "login") {
			return []float32{1, 0, 0, 0}
		}
		return []float32{0, 1, 0, 0}
	})
	fillGeneration(ctx, t, store, idx, emb)

	res, err := Hybrid(ctx, store, idx, emb, HybridParams{
		ProjectID: proj.ID, Query: "login race", Limit: 10, Requested: "hybrid",
		Labels: []string{"bug"},
	})
	if err != nil {
		t.Fatalf("hybridSearch: %v", err)
	}
	if res.Mode != ModeHybrid {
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

	idx := daemontest.OpenTestVectorIndex(t)
	activateFixedGeneration(ctx, t, store, idx)
	emb := daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0})

	res, err := Hybrid(ctx, store, idx, emb, HybridParams{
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
	res, err = Hybrid(ctx, store, idx, emb, HybridParams{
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

	idx := daemontest.OpenTestVectorIndex(t)
	activateFixedGeneration(ctx, t, store, idx)
	counting := &labelsByIssuesCountingStore{Storage: store}
	_, err = Hybrid(ctx, counting, idx, daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0}), HybridParams{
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
// serves label filters too: FetchCap unlabeled chunks can fill the entire
// first KNN batch, and the one labeled match only surfaces because the leg
// re-queries at KnnDeepLimit. The index holds fewer chunks than that ceiling,
// so the short result is exact and must not be flagged degraded.
func TestVectorLegLabelFilterUsesDeepRetry(t *testing.T) {
	SetCandidateLimitsForTest(t, 20, 60)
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
	// FetchCap+1 unlabeled issues whose vectors outscore the target, so the
	// first batch holds only issues the label filter drops.
	for i := range FetchCap + 1 {
		if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: proj.ID, Title: fmt.Sprintf("distractor %d", i), Body: "x", Author: "a",
		}); err != nil {
			t.Fatal(err)
		}
	}

	idx := daemontest.OpenTestVectorIndex(t)
	fillGeneration(ctx, t, store, idx, daemontest.LabelAxisEmbedClient(t))

	emb := daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0})
	res, err := Hybrid(ctx, store, idx, emb, HybridParams{
		ProjectID: proj.ID, Query: "login race", Limit: 10, Requested: "semantic",
		Labels: []string{"bug"},
	})
	if err != nil {
		t.Fatalf("hybridSearch: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Issue.UID != target.UID {
		t.Fatalf("the labeled issue must survive %d higher-scoring unlabeled chunks, got %q",
			FetchCap+1, hitTitles(res.Hits))
	}
	if res.Degraded {
		t.Fatalf("a deep batch the index could not fill means exact results, not a degrade: %q", res.DegradedReason)
	}
}

// TestVectorLegLabelFilterRetriesPastStaleInitialSQLiteWindow pins the raw
// FetchCap boundary used by SQLite vec0. A stale vector still occupies a raw
// KNN slot even though the freshness join removes it from returned hits, so
// the retry decision cannot rely on len(hits) alone.
func TestVectorLegLabelFilterRetriesPastStaleInitialSQLiteWindow(t *testing.T) {
	SetCandidateLimitsForTest(t, 20, 60)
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
	for i := range FetchCap - 1 {
		if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: proj.ID, Title: fmt.Sprintf("distractor %d", i), Body: "x", Author: "a",
		}); err != nil {
			t.Fatal(err)
		}
	}

	idx := daemontest.OpenTestVectorIndex(t)
	fillGeneration(ctx, t, store, idx, daemontest.MappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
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

	res, err := Hybrid(ctx, store, idx, daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0}), HybridParams{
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
	SetCandidateLimitsForTest(t, 20, 60)
	tests := []struct {
		name                     string
		strongChunks, weakChunks int
	}{
		{"exactly the deep limit", KnnDeepLimit - daemontest.CeilingSurvivors, 0},
		{"deep probe falls below cosine floor", KnnDeepLimit - daemontest.CeilingSurvivors, 1},
		{"first probe falls below cosine floor", 0, FetchCap + 1 - daemontest.CeilingSurvivors},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			store := newReconcilerTestStore(t)
			proj, err := store.CreateProject(ctx, "spoke-project")
			if err != nil {
				t.Fatal(err)
			}
			for i := range daemontest.CeilingSurvivors {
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
			// Each stride adds one chunk. The short title fits in the overlap.
			const stride = embedding.RecipeSplitMaxRunes - embedding.RecipeSplitOverlap
			for marker, chunks := range map[string]int{"s": tt.strongChunks, "w": tt.weakChunks} {
				if chunks == 0 {
					continue
				}
				_, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: proj.ID, Title: marker, Body: strings.Repeat(marker, chunks*stride), Author: "a",
				})
				require.NoError(t, err)
			}

			idx := daemontest.OpenTestVectorIndex(t)
			fillGeneration(ctx, t, store, idx, daemontest.MappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
				switch text[0] {
				case 's':
					return []float32{0.9, 0.43589, 0, 0}
				case 'w':
					return []float32{0.2, 0.9799, 0, 0}
				default:
					return []float32{1, 0, 0, 0}
				}
			}))

			reads := &vectorReadStore{Storage: store}
			res, err := Hybrid(ctx, reads, idx, daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0}), HybridParams{
				ProjectID: proj.ID, Query: "semantic query", Limit: 10, Requested: "semantic",
				Labels: []string{"bug"},
			})
			if err != nil {
				t.Fatalf("a deep batch with no relevant unseen candidate must be exact: %v", err)
			}
			if tt.strongChunks == 0 {
				require.Equal(t, []int{daemontest.CeilingSurvivors}, reads.batchSizes, "a below-floor probe must not trigger a second hydration")
			} else {
				require.Equal(t, []int{daemontest.CeilingSurvivors + 1, daemontest.CeilingSurvivors + 1}, reads.batchSizes, "both windows must hydrate the labeled issues and the strong distractor")
			}
			if res.Degraded {
				t.Fatalf("exact semantic results must not degrade: %q", res.DegradedReason)
			}
			if len(res.Hits) != daemontest.CeilingSurvivors {
				t.Fatalf("hits = %d, want %d relevant labeled candidates", len(res.Hits), daemontest.CeilingSurvivors)
			}
		})
	}
}

// TestSearchLabelCeilingHonorsModeStrictness pins the split between explicit
// modes, which fail when the bounded semantic leg cannot prove completeness,
// and auto mode, which may return the reachable hits with a degraded signal.
func TestSearchLabelCeilingHonorsModeStrictness(t *testing.T) {
	SetCandidateLimitsForTest(t, 20, 60)
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, err := store.CreateProject(ctx, "spoke-project")
	if err != nil {
		t.Fatal(err)
	}
	beyond := daemontest.SeedLabelCeilingCorpus(ctx, t, store, proj.ID, KnnDeepLimit)
	idx := daemontest.OpenTestVectorIndex(t)
	fillGeneration(ctx, t, store, idx, daemontest.LabelAxisEmbedClient(t))
	emb := daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0})

	for _, requested := range []string{"semantic", "hybrid"} {
		_, err := Hybrid(ctx, store, idx, emb, HybridParams{
			ProjectID: proj.ID, Query: "login race", Limit: 10, Requested: requested,
			Labels: []string{"bug"},
		})
		if err == nil {
			t.Fatalf("explicit %s must fail when label filtering exhausts the semantic candidate ceiling", requested)
		}
		var me *ModeError
		if !errors.As(err, &me) {
			t.Fatalf("explicit %s error = %T, want *modeError", requested, err)
		}
		if me.Status() != http.StatusServiceUnavailable {
			t.Fatalf("explicit %s status = %d, want 503", requested, me.Status())
		}
	}

	res, err := Hybrid(ctx, store, idx, emb, HybridParams{
		ProjectID: proj.ID, Query: "login race", Limit: 10, Requested: "auto",
		Labels: []string{"bug"},
	})
	if err != nil {
		t.Fatalf("auto search must report bounded incompleteness as a degraded response: %v", err)
	}
	if res.Mode != ModeHybrid {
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
	if len(res.Hits) != daemontest.CeilingSurvivors {
		t.Fatalf("want the %d reachable labeled issues, got %q", daemontest.CeilingSurvivors, hitTitles(res.Hits))
	}
	for _, h := range res.Hits {
		if h.Issue.UID == beyond.UID {
			t.Fatalf("fixture is wrong: %q must rank beyond the ceiling for this test to mean anything", beyond.Title)
		}
	}

	// Same exhausted ceiling, but the survivors already fill the limit: the
	// caller's page is complete, so there is nothing to report.
	res, err = Hybrid(ctx, store, idx, emb, HybridParams{
		ProjectID: proj.ID, Query: "login race", Limit: daemontest.CeilingSurvivors - 1, Requested: "semantic",
		Labels: []string{"bug"},
	})
	if err != nil {
		t.Fatalf("hybridSearch at a filled limit: %v", err)
	}
	if res.Degraded {
		t.Fatalf("a limit the survivors fill is not incomplete, got %q", res.DegradedReason)
	}
	if len(res.Hits) != daemontest.CeilingSurvivors-1 {
		t.Fatalf("want a full page of %d hits, got %q", daemontest.CeilingSurvivors-1, hitTitles(res.Hits))
	}
}

func TestSearchLabelCeilingProbeSurvivesStaleSQLiteVector(t *testing.T) {
	SetCandidateLimitsForTest(t, 20, 60)
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, err := store.CreateProject(ctx, "spoke-project")
	if err != nil {
		t.Fatal(err)
	}
	daemontest.SeedLabelCeilingCorpus(ctx, t, store, proj.ID, KnnDeepLimit)
	stale, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: proj.ID, Title: "stale candidate", Body: "x", Author: "a",
	})
	if err != nil {
		t.Fatal(err)
	}

	idx := daemontest.OpenTestVectorIndex(t)
	fillGeneration(ctx, t, store, idx, daemontest.MappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
		switch {
		case strings.HasPrefix(text, "stale"):
			return []float32{0.85, 0.52678, 0, 0}
		case strings.HasPrefix(text, "distractor"):
			var i int
			if n, _ := fmt.Sscanf(text, "distractor %d", &i); n == 1 && i < FetchCap {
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

	_, err = Hybrid(ctx, store, idx, daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0}), HybridParams{
		ProjectID: proj.ID, Query: "semantic query", Limit: 10, Requested: "semantic",
		Labels: []string{"bug"},
	})
	if err == nil {
		t.Fatal("a stale SQLite vector must not hide a relevant raw probe beyond the candidate ceiling")
	}
	var me *ModeError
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
	SetCandidateLimitsForTest(t, 20, 60)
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
	daemontest.SeedLabelCeilingCorpus(ctx, t, store, proj.ID, KnnDeepLimit)
	// Ranked below every distractor in the other project. Those candidates must
	// not crowd out a project-scoped search.
	if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: sibling.ID, Title: "target login race in the sibling project", Body: "x", Author: "a",
	}); err != nil {
		t.Fatal(err)
	}
	idx := daemontest.OpenTestVectorIndex(t)
	fillGeneration(ctx, t, store, idx, daemontest.LabelAxisEmbedClient(t))
	emb := daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0})

	res, err := Hybrid(ctx, store, idx, emb, HybridParams{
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

	res, err = Hybrid(ctx, store, idx, emb, HybridParams{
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

type vectorReadStore struct {
	db.Storage
	batchSizes []int
}

func (s *vectorReadStore) IssuesByUIDs(ctx context.Context, uids []string, inc db.IncludeDeleted) (map[string]db.Issue, error) {
	s.batchSizes = append(s.batchSizes, len(uids))
	return s.Storage.IssuesByUIDs(ctx, uids, inc)
}

func TestHydrateVectorHitsStopsAfterLabeledBatch(t *testing.T) {
	ctx := t.Context()
	store := &vectorReadStore{Storage: newReconcilerTestStore(t)}
	p, err := store.CreateProject(ctx, "example")
	require.NoError(t, err)
	target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "target", Author: "tester"})
	require.NoError(t, err)
	_, err = store.AddLabel(ctx, target.ID, "bug", "tester")
	require.NoError(t, err)

	hits := []kitvec.Hit[string]{
		{Doc: target.UID, Score: 1},
		{Doc: "trailing", Score: 0.9},
	}
	got, err := hydrateVectorHits(ctx, store, hits, HybridParams{ProjectID: p.ID}, 1, newLabelFilter([]string{"bug"}, nil))
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, target.UID, got[0].Issue.UID)
	require.Equal(t, []int{1}, store.batchSizes)
}

func TestCommentEmbeddingSearch(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	idx := daemontest.OpenTestVectorIndex(t)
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
	emb := daemontest.MappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
		switch text {
		case embedding.EmbedText("weak issue", ""):
			return []float32{.6, .8, 0, 0}
		case "reconnect storm", "first reply", "second reply":
			return []float32{1, 0, 0, 0}
		case "use exponential backoff":
			return []float32{.8, .6, 0, 0}
		case "retry later":
			return []float32{.6, .8, 0, 0}
		}
		return []float32{0, 1, 0, 0}
	})
	cfg := config.EmbeddingsConfig{Comments: true}
	r := NewConfiguredEmbeddingReconciler(store, idx, emb, cfg, httpd.EventPublisher{}, nil, nil, nil, nil, nil)
	require.NoError(t, r.ReconcileOnce(ctx))
	p := HybridParams{ProjectID: project.ID, Query: "reconnect storm", Limit: 10}
	for _, mode := range []string{"semantic", "hybrid"} {
		p.Requested = mode
		counting := &labelsByIssuesCountingStore{Storage: store}
		res, err := Hybrid(ctx, counting, idx, emb, p)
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
	hits, _, err := QueryIndex(ctx, store, idx, emb.Generation().Fingerprint(), []float32{1, 0, 0, 0}, p, 10)
	require.NoError(t, err)
	require.Empty(t, hits)

	// Two comments on one issue fill the first window. Its next comment
	// match beats the weaker issue that would otherwise fill the result.
	create(project.ID, "weak issue")
	strong := create(project.ID, "strong discussion", "first reply", "second reply")
	require.NoError(t, r.ReconcileOnce(ctx))
	SetCandidateLimitsForTest(t, 2, 10)
	p.AllowedIssueIDs = nil
	hits, _, err = QueryIndex(ctx, store, idx, emb.Generation().Fingerprint(), []float32{1, 0, 0, 0}, p, 2)
	require.NoError(t, err)
	require.Len(t, hits, 2)
	require.Equal(t, strong.UID, hits[0].Issue.UID)
	require.Equal(t, issue.UID, hits[1].Issue.UID)
}
