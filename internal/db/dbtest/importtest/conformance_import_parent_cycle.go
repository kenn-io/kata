package importtest

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// checkImportParentCycle pins that a source import refuses a parent link that
// would close a cycle with a local parent link, and rolls back the whole
// batch. The existing-parent check still runs first: when the importing child
// already has a local parent, that conflict wins (and PreserveLocalParentConflicts
// skips it) before the cycle walk is reached.
func checkImportParentCycle(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	if err != nil {
		return err
	}
	at := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	items := []db.ImportItem{
		{ExternalID: "issue-a", Title: "Issue A", Author: "user-a", Status: "open", CreatedAt: at, UpdatedAt: at},
		{ExternalID: "issue-c", Title: "Issue C", Author: "user-a", Status: "open", CreatedAt: at, UpdatedAt: at},
	}
	if _, _, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "agent-a", Items: items,
	}); err != nil {
		return err
	}
	issueID := func(externalID string) int64 {
		mapping, err := store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", externalID)
		require.NoError(t, err)
		require.NotNil(t, mapping.IssueID)
		return *mapping.IssueID
	}
	issueA, issueC := issueID("issue-a"), issueID("issue-c")
	localParent, err := store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: issueC, ToIssueID: issueA, Type: "parent", Author: "user-a",
	})
	if err != nil {
		return err
	}

	later := at.Add(time.Hour)
	cycleItems := []db.ImportItem{
		{
			ExternalID: "issue-a", Title: "Issue A from source", Author: "user-a", Status: "open",
			CreatedAt: at, UpdatedAt: later,
			Links: []db.ImportLink{{Type: "parent", TargetExternalID: "issue-c"}},
		},
		items[1],
		{ExternalID: "issue-b", Title: "Issue B", Author: "user-a", Status: "open", CreatedAt: later, UpdatedAt: later},
	}
	assertCycleRefused := func(preserve bool) {
		before, err := store.MaxEventID(ctx)
		require.NoError(t, err)
		_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{
			ProjectID: project.ID, Source: "tracker", Actor: "agent-a", Items: cycleItems,
			PreserveLocalParentConflicts: preserve,
		})
		require.ErrorIs(t, err, db.ErrParentCycle, "preserve=%v", preserve)

		after, err := store.MaxEventID(ctx)
		require.NoError(t, err)
		assert.Equal(t, before, after, "a refused import must append no events (preserve=%v)", preserve)
		a, err := store.IssueByID(ctx, issueA)
		require.NoError(t, err)
		assert.Equal(t, "Issue A", a.Title, "a refused import must roll back issue updates (preserve=%v)", preserve)
		_, err = store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", "issue-b")
		assert.ErrorIs(t, err, db.ErrNotFound, "a refused import must not create batch issues (preserve=%v)", preserve)
		_, err = store.LinkByEndpoints(ctx, issueA, issueC, "parent")
		assert.ErrorIs(t, err, db.ErrNotFound, "the cycle-closing parent must not be stored (preserve=%v)", preserve)
		kept, err := store.LinkByID(ctx, localParent.ID)
		require.NoError(t, err)
		assert.Equal(t, issueC, kept.FromIssueID)
		assert.Equal(t, issueA, kept.ToIssueID)
	}
	assertCycleRefused(false)
	// A has no local parent, so preserving local parent conflicts has
	// nothing to skip and must not mask the cycle.
	assertCycleRefused(true)

	// Give A its own local parent: the existing-parent conflict now wins
	// over the cycle, matching the ordering of the live link path.
	rootItems := []db.ImportItem{{ExternalID: "issue-root", Title: "Root", Author: "user-a", Status: "open", CreatedAt: at, UpdatedAt: at}}
	if _, _, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "local", Actor: "agent-a", Items: rootItems,
	}); err != nil {
		return err
	}
	rootMapping, err := store.ImportMappingBySource(ctx, project.ID, "local", "issue", "issue-root")
	if err != nil {
		return err
	}
	require.NotNil(t, rootMapping.IssueID)
	aParent, err := store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: issueA, ToIssueID: *rootMapping.IssueID, Type: "parent", Author: "user-a",
	})
	if err != nil {
		return err
	}
	_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "agent-a", Items: cycleItems,
	})
	assert.ErrorIs(t, err, db.ErrParentAlreadySet)
	result, _, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "agent-a", Items: cycleItems,
		PreserveLocalParentConflicts: true,
	})
	if err != nil {
		return err
	}
	assert.Equal(t, 1, result.Created)
	assert.Equal(t, 1, result.Updated)
	_, err = store.LinkByID(ctx, aParent.ID)
	assert.NoError(t, err)
	_, err = store.LinkByID(ctx, localParent.ID)
	assert.NoError(t, err)
	_, err = store.LinkByEndpoints(ctx, issueA, issueC, "parent")
	assert.ErrorIs(t, err, db.ErrNotFound)
	return nil
}

// checkImportParentSwap pins that one batch can swap an imported parent and
// child in either item order. The batch's end state has no cycle, so the item
// that adds the new parent link must not be refused because the other item's
// old link has not been removed yet.
func checkImportParentSwap(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	at := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	for _, cParentFirst := range []bool{true, false} {
		project, err := store.CreateProject(ctx, fmt.Sprintf("spoke-project-swap-%v", cParentFirst))
		if err != nil {
			return err
		}
		// C starts as A's imported child.
		before := []db.ImportItem{
			{ExternalID: "issue-a", Title: "Issue A", Author: "user-a", Status: "open", CreatedAt: at, UpdatedAt: at},
			{
				ExternalID: "issue-c", Title: "Issue C", Author: "user-a", Status: "open", CreatedAt: at, UpdatedAt: at,
				Links: []db.ImportLink{{Type: "parent", TargetExternalID: "issue-a"}},
			},
		}
		if _, _, err := store.ImportBatch(ctx, db.ImportBatchParams{
			ProjectID: project.ID, Source: "tracker", Actor: "agent-a", Items: before,
		}); err != nil {
			return err
		}
		issueID := func(externalID string) int64 {
			mapping, err := store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", externalID)
			require.NoError(t, err)
			require.NotNil(t, mapping.IssueID)
			return *mapping.IssueID
		}
		issueA, issueC := issueID("issue-a"), issueID("issue-c")

		// The source now has A under C and C with no parent.
		later := at.Add(time.Hour)
		aUnderC := db.ImportItem{
			ExternalID: "issue-a", Title: "Issue A", Author: "user-a", Status: "open", CreatedAt: at, UpdatedAt: later,
			Links: []db.ImportLink{{Type: "parent", TargetExternalID: "issue-c"}},
		}
		cNoParent := db.ImportItem{ExternalID: "issue-c", Title: "Issue C", Author: "user-a", Status: "open", CreatedAt: at, UpdatedAt: later}
		swap := []db.ImportItem{aUnderC, cNoParent}
		if !cParentFirst {
			swap = []db.ImportItem{cNoParent, aUnderC}
		}
		_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{
			ProjectID: project.ID, Source: "tracker", Actor: "agent-a", Items: swap,
		})
		require.NoError(t, err, "swapping parent and child must succeed in either item order (A first=%v)", cParentFirst)
		_, err = store.LinkByEndpoints(ctx, issueA, issueC, "parent")
		assert.NoError(t, err, "A must end under C (A first=%v)", cParentFirst)
		_, err = store.LinkByEndpoints(ctx, issueC, issueA, "parent")
		assert.ErrorIs(t, err, db.ErrNotFound, "C's old parent link must be gone (A first=%v)", cParentFirst)
	}
	return nil
}
