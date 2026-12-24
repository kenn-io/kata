package dbtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func beadsImport(t *testing.T, store db.Storage, project db.Project, items ...db.ImportItem) map[string]int64 {
	t.Helper()
	_, _, err := store.ImportBatch(t.Context(), db.ImportBatchParams{
		ProjectID: project.ID, Source: "beads", Actor: "importer", Items: items, PreserveLocalParentConflicts: true,
	})
	require.NoError(t, err)
	ids := make(map[string]int64, len(items))
	for _, item := range items {
		mapping, err := store.ImportMappingBySource(t.Context(), project.ID, "beads", "issue", item.ExternalID)
		require.NoError(t, err)
		require.NotNil(t, mapping.IssueID)
		ids[item.ExternalID] = *mapping.IssueID
	}
	return ids
}

func beadsItem(id string, day int, links ...db.ImportLink) db.ImportItem {
	created := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	return db.ImportItem{ExternalID: id, Title: id, Author: "alice", Status: "open", CreatedAt: created, UpdatedAt: created.AddDate(0, 0, day), Links: links}
}

// Older versions stored every dependency as a blocker. An export with an outdated
// child must not remove that link, because it cannot add the parent link.
func checkBeadsOutdatedChildKeepsLink(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "beads-outdated-child")
	require.NoError(t, err)
	parent := db.ImportLink{Type: "parent", TargetExternalID: "epic"}
	ids := beadsImport(t, store, project, beadsItem("epic", 1, db.ImportLink{Type: "blocks", TargetExternalID: "child"}), beadsItem("child", 5))

	beadsImport(t, store, project, beadsItem("epic", 6), beadsItem("child", 4, parent))
	_, err = store.LinkByEndpoints(ctx, ids["epic"], ids["child"], "blocks")
	require.NoError(t, err, "the outdated child cannot end its dependency")

	beadsImport(t, store, project, beadsItem("epic", 6), beadsItem("child", 5, parent))
	_, err = store.LinkByEndpoints(ctx, ids["child"], ids["epic"], "parent")
	require.NoError(t, err, "a current export converts the link")
	_, err = store.LinkByEndpoints(ctx, ids["epic"], ids["child"], "blocks")
	require.ErrorIs(t, err, db.ErrNotFound)
	return nil
}

// Both issues can list the same relation, and Kata stores one link for it.
func checkBeadsRelationListedTwice(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "beads-relation")
	require.NoError(t, err)
	related := func(id string) db.ImportLink { return db.ImportLink{Type: "related", TargetExternalID: id} }
	for _, order := range [][2]string{{"one", "two"}, {"four", "three"}} {
		first, second := order[0], order[1]
		ids := beadsImport(t, store, project, beadsItem(first, 1, related(second)), beadsItem(second, 1, related(first)))
		link, err := store.LinkByEndpoints(ctx, ids[first], ids[second], "related")
		require.NoError(t, err)

		beadsImport(t, store, project, beadsItem(first, 2), beadsItem(second, 1, related(first)))
		_, err = store.LinkByID(ctx, link.ID)
		require.NoError(t, err, "the second issue still lists the relation")

		beadsImport(t, store, project, beadsItem(first, 2), beadsItem(second, 3))
		_, err = store.LinkByID(ctx, link.ID)
		require.ErrorIs(t, err, db.ErrNotFound, "no issue lists the relation")
	}
	return nil
}
