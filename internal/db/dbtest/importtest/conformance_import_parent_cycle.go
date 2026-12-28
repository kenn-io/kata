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
// would close a cycle with local parent links, and rolls back the whole batch.
// Under PreserveLocalParentConflicts only that link is skipped and reported,
// and a later import adds it once the local parent is gone. The existing-parent
// check still runs first.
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
		{ExternalID: "issue-mid", Title: "Issue Mid", Author: "user-a", Status: "open", CreatedAt: at, UpdatedAt: at},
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
	issueA, issueC, issueMid := issueID("issue-a"), issueID("issue-c"), issueID("issue-mid")
	// Locally C is under Mid, and Mid is under A.
	localParent, err := store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: issueC, ToIssueID: issueMid, Type: "parent", Author: "user-a",
	})
	if err != nil {
		return err
	}
	if _, err := store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: issueMid, ToIssueID: issueA, Type: "parent", Author: "user-a",
	}); err != nil {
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
	before, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "agent-a", Items: cycleItems,
	})
	require.ErrorIs(t, err, db.ErrParentCycle)
	assert.ErrorContains(t, err, `issue "issue-a" under parent "issue-c"`)
	after, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	assert.Equal(t, before, after, "a refused import must append no events")
	a, err := store.IssueByID(ctx, issueA)
	require.NoError(t, err)
	assert.Equal(t, "Issue A", a.Title, "a refused import must roll back issue updates")
	_, err = store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", "issue-b")
	assert.ErrorIs(t, err, db.ErrNotFound, "a refused import must not create batch issues")

	// Skipping only the link lets the rest of the batch in. The new issues also
	// form a cycle inside the batch: its first link is kept. An issue under itself
	// is a cycle too.
	skipItems := append([]db.ImportItem{}, cycleItems...)
	skipItems = append(skipItems,
		db.ImportItem{
			ExternalID: "loop-1", Title: "Loop 1", Author: "user-a", Status: "open", CreatedAt: later, UpdatedAt: later,
			Links: []db.ImportLink{{Type: "parent", TargetExternalID: "loop-2"}},
		},
		db.ImportItem{
			ExternalID: "loop-2", Title: "Loop 2", Author: "user-a", Status: "open", CreatedAt: later, UpdatedAt: later,
			Links: []db.ImportLink{{Type: "parent", TargetExternalID: "loop-1"}},
		},
		db.ImportItem{
			ExternalID: "self", Title: "Self", Author: "user-a", Status: "open", CreatedAt: later, UpdatedAt: later,
			Links: []db.ImportLink{{Type: "parent", TargetExternalID: "self"}},
		},
	)
	reasons := func(result db.ImportBatchResult) map[string]string {
		out := map[string]string{}
		for _, item := range result.Items {
			if item.Reason != "" {
				out[item.ExternalID] = item.Reason
			}
		}
		return out
	}
	preserving := db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "agent-a", Items: skipItems,
		PreserveLocalParentConflicts:   true,
		ReconcileLinkTypesForUnchanged: map[string]bool{"parent": true},
	}
	result, _, err := store.ImportBatch(ctx, preserving)
	require.NoError(t, err)
	assert.Equal(t, 4, result.Created)
	assert.Equal(t, 1, result.Updated)
	assert.Equal(t, 1, result.Links)
	c, err := store.IssueByID(ctx, issueC)
	require.NoError(t, err)
	loop1, err := store.IssueByID(ctx, issueID("loop-1"))
	require.NoError(t, err)
	self, err := store.IssueByID(ctx, issueID("self"))
	require.NoError(t, err)
	wantReasons := map[string]string{
		"issue-a": db.ImportParentCycleSkipReason(c.ShortID),
		"loop-2":  db.ImportParentCycleSkipReason(loop1.ShortID),
		"self":    db.ImportParentCycleSkipReason(self.ShortID),
	}
	assert.Equal(t, wantReasons, reasons(result))
	_, err = store.LinkByID(ctx, localParent.ID)
	require.NoError(t, err)
	_, err = store.LinkByEndpoints(ctx, issueA, issueC, "parent")
	require.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.LinkByEndpoints(ctx, loop1.ID, issueID("loop-2"), "parent")
	require.NoError(t, err)

	// The conflict stays reported, and the link is added once it is gone.
	result, events, err := store.ImportBatch(ctx, preserving)
	require.NoError(t, err)
	assert.Empty(t, events)
	assert.Equal(t, wantReasons, reasons(result))
	require.NoError(t, store.DeleteLinkByID(ctx, localParent.ID))
	result, _, err = store.ImportBatch(ctx, preserving)
	require.NoError(t, err)
	delete(wantReasons, "issue-a")
	assert.Equal(t, wantReasons, reasons(result))
	added, err := store.LinkByEndpoints(ctx, issueA, issueC, "parent")
	require.NoError(t, err)

	// Restore the cycle for the ordering check below.
	require.NoError(t, store.DeleteLinkByID(ctx, added.ID))
	localParent, err = store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: issueC, ToIssueID: issueMid, Type: "parent", Author: "user-a",
	})
	require.NoError(t, err)
	latest := later.Add(time.Hour)
	cycleItems[0].Title, cycleItems[0].UpdatedAt = "Issue A again", latest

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
	result, _, err = store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "agent-a", Items: cycleItems,
		PreserveLocalParentConflicts: true,
	})
	if err != nil {
		return err
	}
	assert.Equal(t, 1, result.Updated)
	assert.Empty(t, reasons(result))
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
