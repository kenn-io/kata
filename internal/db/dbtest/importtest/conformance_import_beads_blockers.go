package importtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
)

func checkBeadsReimportBlockers(t *testing.T, d db.Storage) error {
	t.Helper()
	ctx := t.Context()
	ts := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	const blocker, waiting = 0, 1
	setup := func(t *testing.T, name string) (db.ImportBatchParams, func() int, func() db.Link) {
		t.Helper()
		p, err := d.CreateProject(ctx, "beads-blockers-"+name)
		require.NoError(t, err)
		batch := db.ImportBatchParams{ProjectID: p.ID, Source: "beads", Actor: "importer", SourceOwnsContent: true, Items: []db.ImportItem{
			{ExternalID: "foundation", Title: "Foundation", Author: "alice", Status: "open", CreatedAt: ts, UpdatedAt: ts},
			{ExternalID: "walls", Title: "Walls", Author: "alice", Status: "open", CreatedAt: ts, UpdatedAt: ts},
		}}
		importAgain := func() int {
			t.Helper()
			db.SetBeadsBlockers(batch.Items)
			result, _, err := d.ImportBatch(ctx, batch)
			require.NoError(t, err)
			return result.Links
		}
		link := func() db.Link {
			t.Helper()
			from, err := d.ImportMappingBySource(ctx, p.ID, "beads", "issue", "foundation")
			require.NoError(t, err)
			to, err := d.ImportMappingBySource(ctx, p.ID, "beads", "issue", "walls")
			require.NoError(t, err)
			found, err := d.LinkByEndpoints(ctx, *from.IssueID, *to.IssueID, "blocks")
			require.NoError(t, err)
			return found
		}
		return batch, importAgain, link
	}
	blocks := []db.ImportLink{{Type: "blocks", TargetExternalID: "walls"}}

	t.Run("dependency added on its own", func(t *testing.T) {
		batch, importAgain, link := setup(t, "added")
		assert.Zero(t, importAgain())
		batch.Items[blocker].Links = blocks
		assert.Equal(t, 1, importAgain())
		link()
		assert.Zero(t, importAgain())
	})
	t.Run("removed link stays removed", func(t *testing.T) {
		batch, importAgain, link := setup(t, "removed")
		batch.Items[blocker].Links = blocks
		assert.Equal(t, 1, importAgain())
		require.NoError(t, d.DeleteLinkByID(ctx, link().ID))
		assert.Zero(t, importAgain())
		batch.Items[waiting].UpdatedAt = ts.Add(time.Hour)
		assert.Zero(t, importAgain(), "waiting issue changed")
		batch.Items[blocker].UpdatedAt = ts.Add(time.Hour)
		assert.Zero(t, importAgain(), "blocking issue changed")

		// Beads dropped the dependency and later added it again.
		batch.Items[blocker].Links = nil
		assert.Zero(t, importAgain())
		batch.Items[blocker].Links = blocks
		assert.Equal(t, 1, importAgain())
	})
	t.Run("waiting issue imported alone", func(t *testing.T) {
		batch, importAgain, link := setup(t, "alone")
		batch.Items[blocker].Links = blocks
		assert.Equal(t, 1, importAgain())
		require.NoError(t, d.DeleteLinkByID(ctx, link().ID))
		for _, change := range []time.Duration{0, time.Hour} {
			batch.Items[waiting].UpdatedAt = ts.Add(change)
			alone := batch
			alone.Items = []db.ImportItem{batch.Items[waiting]}
			db.SetBeadsBlockers(alone.Items)
			result, _, err := d.ImportBatch(ctx, alone)
			require.NoError(t, err)
			assert.Zero(t, result.Links)
			assert.Zero(t, importAgain(), "changed by %s", change)
		}
	})
	t.Run("new waiting issue", func(t *testing.T) {
		batch, importAgain, _ := setup(t, "new")
		assert.Zero(t, importAgain())
		batch.Items[blocker].Links = []db.ImportLink{{Type: "blocks", TargetExternalID: "roof"}}
		roof := batch.Items[waiting]
		roof.ExternalID, roof.Title = "roof", "Roof"
		batch.Items = append(batch.Items, roof)
		db.SetBeadsBlockers(batch.Items)
		result, _, err := d.ImportBatch(ctx, batch)
		require.NoError(t, err)
		assert.Equal(t, 1, result.Links)
	})
	t.Run("no recorded blockers", func(t *testing.T) {
		batch, importAgain, link := setup(t, "upgrade")
		batch.Items[blocker].Links = blocks
		// Earlier versions did not record blockers.
		_, _, err := d.ImportBatch(ctx, batch)
		require.NoError(t, err)
		require.NoError(t, d.DeleteLinkByID(ctx, link().ID))
		batch.Items[waiting].UpdatedAt = ts.Add(time.Hour)
		assert.Zero(t, importAgain())
		batch.Items[blocker].UpdatedAt = ts.Add(time.Hour)
		assert.Zero(t, importAgain(), "the first import recorded the blocker")
	})
	t.Run("outdated copies", func(t *testing.T) {
		batch, importAgain, link := setup(t, "outdated")
		batch.Items[blocker].UpdatedAt = ts.Add(time.Hour)
		batch.Items[waiting].UpdatedAt = ts.Add(time.Hour)
		assert.Zero(t, importAgain())
		batch.Items[blocker].Links = blocks
		batch.Items[waiting].UpdatedAt = ts
		assert.Zero(t, importAgain(), "waiting issue is outdated")
		batch.Items[blocker].UpdatedAt = ts
		batch.Items[waiting].UpdatedAt = ts.Add(time.Hour)
		assert.Equal(t, 1, importAgain(), "only the blocking issue is outdated")
		link()
	})
	return nil
}
