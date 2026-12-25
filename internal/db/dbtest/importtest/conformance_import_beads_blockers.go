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
			result, _, err := d.ImportBatch(ctx, alone)
			require.NoError(t, err)
			assert.Zero(t, result.Links)
			assert.Zero(t, importAgain(), "changed by %s", change)
		}
	})
	t.Run("blocker imported alone", func(t *testing.T) {
		batch, importAgain, link := setup(t, "blocker-alone")
		importBlocker := func(links []db.ImportLink) int {
			batch.Items[blocker].Links = links
			alone := batch
			alone.Items = []db.ImportItem{batch.Items[blocker]}
			result, _, err := d.ImportBatch(ctx, alone)
			require.NoError(t, err)
			return result.Links
		}
		assert.Zero(t, importAgain())
		assert.Equal(t, 1, importBlocker(blocks), "adds the dependency")
		require.NoError(t, d.DeleteLinkByID(ctx, link().ID))
		assert.Zero(t, importAgain(), "full import after the link was removed")
		batch.Items[blocker].UpdatedAt = ts.Add(time.Hour)
		assert.Zero(t, importBlocker(blocks), "blocking issue changed")
		assert.Zero(t, importAgain())
	})
	t.Run("blocker imported alone drops the dependency", func(t *testing.T) {
		batch, importAgain, link := setup(t, "blocker-drops")
		batch.Items[blocker].Links = blocks
		assert.Equal(t, 1, importAgain())
		batch.Items[blocker].UpdatedAt = ts.Add(time.Hour)
		batch.Items[blocker].Links = nil
		alone := batch
		alone.Items = []db.ImportItem{batch.Items[blocker]}
		_, _, err := d.ImportBatch(ctx, alone)
		require.NoError(t, err)
		batch.Items[blocker].Links = blocks
		assert.Equal(t, 1, importAgain(), "added again")
		link()
	})
	t.Run("new waiting issue", func(t *testing.T) {
		batch, importAgain, _ := setup(t, "new")
		assert.Zero(t, importAgain())
		batch.Items[blocker].Links = []db.ImportLink{{Type: "blocks", TargetExternalID: "roof"}}
		roof := batch.Items[waiting]
		roof.ExternalID, roof.Title = "roof", "Roof"
		batch.Items = append(batch.Items, roof)
		result, _, err := d.ImportBatch(ctx, batch)
		require.NoError(t, err)
		assert.Equal(t, 1, result.Links)
	})
	// Versions up to 0.28.0 saved no blocks list, so the first import cannot tell
	// a removed link from a new dependency.
	for _, first := range []string{"full", "waiting issue only"} {
		t.Run("upgrade then "+first+" import", func(t *testing.T) {
			batch, importAgain, link := setup(t, "upgrade-"+first)
			batch.Items[blocker].Links = blocks
			assert.Equal(t, 1, importAgain())
			require.NoError(t, d.DeleteLinkByID(ctx, link().ID))
			for _, item := range batch.Items {
				mapping, err := d.ImportMappingBySource(ctx, batch.ProjectID, "beads", "issue", item.ExternalID)
				require.NoError(t, err)
				mapping.SourceSnapshot.Blocks = nil
				mapping, err = d.UpsertImportMapping(ctx, db.ImportMappingParams{
					Source: "beads", ExternalID: item.ExternalID, ObjectType: "issue", ProjectID: batch.ProjectID,
					IssueID: mapping.IssueID, SourceUpdatedAt: mapping.SourceUpdatedAt, SourceSnapshot: mapping.SourceSnapshot,
				})
				require.NoError(t, err)
				require.Nil(t, mapping.SourceSnapshot.Blocks)
			}
			batch.Items[waiting].UpdatedAt = ts.Add(time.Hour)
			if first != "full" {
				alone := batch
				alone.Items = []db.ImportItem{batch.Items[waiting]}
				_, _, err := d.ImportBatch(ctx, alone)
				require.NoError(t, err)
			}
			assert.Zero(t, importAgain())
			batch.Items[blocker].UpdatedAt = ts.Add(time.Hour)
			assert.Zero(t, importAgain(), "the full import recorded the dependency")
		})
	}
	// Kata records a dependency on the blocker, so it can't tell that the waiting
	// issue's copy is outdated. Its dependencies count, but nothing else does.
	t.Run("outdated waiting issue", func(t *testing.T) {
		batch, importAgain, link := setup(t, "outdated-waiting")
		batch.Items[waiting].UpdatedAt = ts.Add(time.Hour)
		assert.Zero(t, importAgain())

		batch.Items[blocker].Links = blocks
		batch.Items[waiting].UpdatedAt = ts
		batch.Items[waiting].Title = "Outdated title"
		assert.Equal(t, 1, importAgain(), "a dropped dependency comes back")
		issue, err := d.IssueByID(ctx, link().ToIssueID)
		require.NoError(t, err)
		assert.Equal(t, "Walls", issue.Title)

		batch.Items[blocker].Links = nil
		assert.Zero(t, importAgain())
		require.NoError(t, d.DeleteLinkByID(ctx, link().ID))
		batch.Items[blocker].Links = blocks
		assert.Equal(t, 1, importAgain(), "a removed link comes back")
	})
	// An outdated copy of the blocker changes no links, so a new dependency waits
	// for a current copy.
	t.Run("outdated blocker", func(t *testing.T) {
		batch, importAgain, link := setup(t, "outdated-blocker")
		batch.Items[blocker].UpdatedAt = ts.Add(time.Hour)
		assert.Zero(t, importAgain())

		batch.Items[blocker].Links = blocks
		batch.Items[blocker].UpdatedAt = ts
		batch.Items[blocker].Title = "Outdated title"
		assert.Zero(t, importAgain())
		batch.Items[blocker].UpdatedAt = ts.Add(time.Hour)
		batch.Items[blocker].Title = "Foundation"
		assert.Equal(t, 1, importAgain())

		batch.Items[blocker].Links = nil
		batch.Items[blocker].UpdatedAt = ts
		batch.Items[blocker].Title = "Outdated title"
		batch.Items[waiting].Links = []db.ImportLink{{Type: "parent", TargetExternalID: "foundation"}}
		assert.Zero(t, importAgain())
		issue, err := d.IssueByID(ctx, link().FromIssueID)
		require.NoError(t, err)
		assert.Equal(t, "Foundation", issue.Title)
	})
	return nil
}
