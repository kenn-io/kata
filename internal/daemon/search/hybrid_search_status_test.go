package search

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
)

// Status changes must take effect without refreshing the embedding index.
func TestSearchStatusTracksCloseAndReopenWithoutReembedding(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "login race", Body: "x", Author: "a",
	})
	require.NoError(t, err)
	_, err = store.AddLabel(ctx, issue.ID, "bug", "a")
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "unlabeled login race", Body: "x", Author: "a",
	})
	require.NoError(t, err)
	idx := daemontest.OpenTestVectorIndex(t)
	activateFixedGeneration(ctx, t, store, idx)
	emb := daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0})

	for _, state := range []string{"open", "closed", "reopened"} {
		t.Run(state, func(t *testing.T) {
			current := state
			switch state {
			case "closed":
				_, _, changed, err := store.CloseIssue(ctx, issue.ID, "done", "a", "", nil)
				require.NoError(t, err)
				require.True(t, changed)
			case "reopened":
				current = "open"
				_, _, changed, err := store.ReopenIssue(ctx, issue.ID, "a")
				require.NoError(t, err)
				require.True(t, changed)
			}
			for _, mode := range []string{"semantic", "hybrid", "lexical", "auto"} {
				for _, status := range []string{"open", "closed", ""} {
					res, err := Hybrid(ctx, store, idx, emb, HybridParams{
						ProjectID: project.ID, Query: "login race", Limit: 10, Requested: mode,
						Status: status, Labels: []string{"bug"},
					})
					require.NoError(t, err, "mode=%s status=%q", mode, status)
					require.False(t, res.Degraded)
					if status != "" && status != current {
						require.Empty(t, res.Hits)
						continue
					}
					require.Len(t, res.Hits, 1)
					require.Equal(t, issue.UID, res.Hits[0].Issue.UID)
					require.Equal(t, current, res.Hits[0].Issue.Status)
					if mode == "hybrid" {
						require.Contains(t, res.Hits[0].MatchedIn, "semantic")
						require.Contains(t, res.Hits[0].MatchedIn, "title")
					}
				}
			}
		})
	}
}

// A status-only filter must trigger deep retrieval and report an exhausted
// candidate budget just as a label filter does.
func TestSearchStatusCandidateLimits(t *testing.T) {
	SetCandidateLimitsForTest(t, 20, 60)
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "target issue", Body: "x", Author: "a",
	})
	require.NoError(t, err)
	idx := daemontest.OpenTestVectorIndex(t)
	seedEmb := daemontest.LabelAxisEmbedClient(t)
	emb := daemontest.FixedVectorEmbedClient(t, []float32{1, 0, 0, 0})
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	closed := 0
	// The rows grow one corpus, so each sees the same issues its own store held.
	for _, tc := range []struct {
		name    string
		closed  int
		bounded bool
	}{
		{name: "deep retry", closed: FetchCap + 1},
		{name: "exact ceiling", closed: KnnDeepLimit - 1},
		{name: "beyond ceiling", closed: KnnDeepLimit + 1, bounded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := make([]db.ImportItem, tc.closed-closed)
			for i := range items {
				n := closed + i
				items[i] = db.ImportItem{
					ExternalID: fmt.Sprint(n), Title: fmt.Sprintf("distractor %d", n), Body: "x", Author: "a",
					Status: "closed", ClosedReason: new("done"), CreatedAt: base, UpdatedAt: base, ClosedAt: &base,
				}
			}
			_, _, err := store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: project.ID, Source: "fixture", Actor: "a", Items: items})
			require.NoError(t, err)
			closed = tc.closed
			fillGeneration(ctx, t, store, idx, seedEmb)
			for _, mode := range []string{"semantic", "hybrid", "auto"} {
				res, err := Hybrid(ctx, store, idx, emb, HybridParams{
					ProjectID: project.ID, Query: "semantic query", Limit: 10, Requested: mode, Status: "open",
				})
				if tc.bounded && mode != "auto" {
					var modeErr *ModeError
					require.ErrorAs(t, err, &modeErr)
					require.Equal(t, http.StatusServiceUnavailable, modeErr.Status())
					continue
				}
				require.NoError(t, err)
				require.Equal(t, tc.bounded, res.Degraded)
				if tc.bounded {
					require.Empty(t, res.Hits)
					require.Equal(t, FilterCeilingReason, res.DegradedReason)
				} else {
					require.Len(t, res.Hits, 1)
					require.Equal(t, target.UID, res.Hits[0].Issue.UID)
				}
			}
		})
	}
}
