// Package beads holds storage conformance checks for Beads reimports.
package beads

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// Reimport checks repeated imports and source updates.
func Reimport(t *testing.T, d db.Storage) error {
	t.Helper()
	ctx := t.Context()
	p, err := d.CreateProject(ctx, "beads")
	require.NoError(t, err)
	ts := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	batch := db.ImportBatchParams{ProjectID: p.ID, Source: "beads", Actor: "importer", Items: []db.ImportItem{
		{ExternalID: "epic", Title: "Epic", Author: "alice", Status: "open", CreatedAt: ts, UpdatedAt: ts, Links: []db.ImportLink{{Type: "blocks", TargetExternalID: "child"}}},
		{ExternalID: "child", Title: "Child", Author: "alice", Status: "open", CreatedAt: ts, UpdatedAt: ts.Add(time.Hour)},
	}}
	_, _, err = d.ImportBatch(ctx, batch)
	require.NoError(t, err)
	epic, err := d.ImportMappingBySource(ctx, p.ID, "beads", "issue", "epic")
	require.NoError(t, err)
	child, err := d.ImportMappingBySource(ctx, p.ID, "beads", "issue", "child")
	require.NoError(t, err)
	local, err := d.CreateLink(ctx, db.CreateLinkParams{FromIssueID: *child.IssueID, ToIssueID: *epic.IssueID, Type: "blocks", Author: "local"})
	require.NoError(t, err)

	partial := batch
	partial.Items = []db.ImportItem{batch.Items[0]}
	partial.Items[0].Links = nil
	_, _, err = d.ImportBatch(ctx, partial)
	require.NoError(t, err)
	block, err := d.LinkByEndpoints(ctx, *epic.IssueID, *child.IssueID, "blocks")
	require.NoError(t, err)
	partial.Items = append(partial.Items, batch.Items[1])
	partial.Items[1].UpdatedAt = ts
	partial.Items[1].Links = []db.ImportLink{{Type: "parent", TargetExternalID: "epic"}}
	_, _, err = d.ImportBatch(ctx, partial)
	require.NoError(t, err)
	_, err = d.LinkByID(ctx, block.ID)
	require.NoError(t, err)

	require.NoError(t, d.DeleteLinkByID(ctx, block.ID))
	_, _, err = d.ImportBatch(ctx, batch)
	require.NoError(t, err)
	_, err = d.LinkByEndpoints(ctx, *epic.IssueID, *child.IssueID, "blocks")
	assert.ErrorIs(t, err, db.ErrNotFound)

	batch.Items[0].UpdatedAt = ts.Add(time.Hour)
	batch.Items = append(batch.Items, db.ImportItem{ExternalID: "other", Title: "Other", Author: "alice", Status: "open", CreatedAt: ts, UpdatedAt: ts, Links: []db.ImportLink{{Type: "blocks", TargetExternalID: "child"}}})
	_, _, err = d.ImportBatch(ctx, batch)
	require.NoError(t, err)
	_, err = d.LinkByEndpoints(ctx, *epic.IssueID, *child.IssueID, "blocks")
	require.NoError(t, err)

	batch.Items[0].Links = nil
	batch.PreserveLocalParentConflicts = true
	batch.Items[2].Links = nil
	batch.Items[1].Links = []db.ImportLink{{Type: "parent", TargetExternalID: "epic"}, {Type: "parent", TargetExternalID: "other"}}
	_, _, err = d.ImportBatch(ctx, batch)
	require.NoError(t, err)
	_, err = d.LinkByEndpoints(ctx, *epic.IssueID, *child.IssueID, "blocks")
	assert.ErrorIs(t, err, db.ErrNotFound)
	parent, err := d.LinkByEndpoints(ctx, *child.IssueID, *epic.IssueID, "parent")
	require.NoError(t, err)
	require.NoError(t, d.DeleteLinkByID(ctx, parent.ID))
	_, _, err = d.ImportBatch(ctx, batch)
	require.NoError(t, err)
	_, err = d.ParentOf(ctx, *child.IssueID)
	assert.ErrorIs(t, err, db.ErrNotFound)

	batch.Items[1].UpdatedAt = ts.Add(2 * time.Hour)
	batch.Items[1].Links = []db.ImportLink{{Type: "related", TargetExternalID: "epic"}}
	_, _, err = d.ImportBatch(ctx, batch)
	require.NoError(t, err)
	related, err := d.LinkByEndpoints(ctx, *epic.IssueID, *child.IssueID, "related")
	require.NoError(t, err)
	require.NoError(t, d.DeleteLinkByID(ctx, related.ID))
	_, _, err = d.ImportBatch(ctx, batch)
	require.NoError(t, err)
	_, err = d.LinkByEndpoints(ctx, *epic.IssueID, *child.IssueID, "related")
	assert.ErrorIs(t, err, db.ErrNotFound)
	_, err = d.LinkByID(ctx, local.ID)
	assert.NoError(t, err)

	// Without a newer timestamp, a moved dependency or an export from an older
	// client leaves the imported links alone.
	batch.Items[1].UpdatedAt = ts.Add(3 * time.Hour)
	batch.Items[1].Links = []db.ImportLink{{Type: "parent", TargetExternalID: "epic"}, {Type: "blocks", TargetExternalID: "other"}}
	_, _, err = d.ImportBatch(ctx, batch)
	require.NoError(t, err)
	other, err := d.ImportMappingBySource(ctx, p.ID, "beads", "issue", "other")
	require.NoError(t, err)
	for _, links := range [][]db.ImportLink{{{Type: "parent", TargetExternalID: "other"}}, nil} {
		batch.Items[1].Links = links
		_, _, err = d.ImportBatch(ctx, batch)
		require.NoError(t, err)
		_, err = d.LinkByEndpoints(ctx, *child.IssueID, *epic.IssueID, "parent")
		assert.NoError(t, err)
		_, err = d.LinkByEndpoints(ctx, *child.IssueID, *other.IssueID, "blocks")
		assert.NoError(t, err)
	}
	return nil
}

// ReimportExpandedBody checks body updates across importer versions.
func ReimportExpandedBody(t *testing.T, d db.Storage) error {
	t.Helper()
	ctx := t.Context()
	p, err := d.CreateProject(ctx, "beads")
	require.NoError(t, err)
	ts := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	const description = "Description"
	const expanded = description + "\n\n## Design\n\nUse a queue"
	const changed = description + "\n\n## Design\n\nUse a stack"
	const local = "Edited in Kata"
	empty := ""
	for _, tc := range []struct {
		name, wantLater                   string
		edited, newerFirst, sourceUpdated bool
	}{
		{name: "upgrade", wantLater: changed},
		{name: "upgrade-edited", edited: true, wantLater: local},
		{name: "upgrade-edited-new-version", edited: true, sourceUpdated: true, wantLater: changed},
		{name: "downgrade", newerFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			older := db.ImportItem{ExternalID: tc.name, Title: "Task", Body: description, Author: "alice", Status: "open", CreatedAt: ts, UpdatedAt: ts}
			newer := older
			newer.Body, newer.ScheduledOn, newer.DeadlineOn = expanded, &empty, &empty
			if tc.name == "upgrade" {
				older.Body += "\nbeads_external_dependency: external:other:api\n"
				older.SourceBody = db.BeadsSourceBody("beads", older.Body)
			}
			apply := func(item db.ImportItem) (db.ImportBatchResult, []db.Event) {
				t.Helper()
				result, events, err := d.ImportBatch(ctx, db.ImportBatchParams{
					ProjectID: p.ID, Source: "beads", Actor: "importer", SourceOwnsContent: true, Items: []db.ImportItem{item},
				})
				require.NoError(t, err)
				return result, events
			}
			if tc.newerFirst {
				apply(newer)
			} else {
				apply(older)
			}
			mapping, err := d.ImportMappingBySource(ctx, p.ID, "beads", "issue", tc.name)
			require.NoError(t, err)
			id := *mapping.IssueID
			want := expanded
			if tc.edited {
				want = local
				_, _, _, err = d.EditIssue(ctx, db.EditIssueParams{IssueID: id, Body: &want, Actor: "editor"})
				require.NoError(t, err)
			}
			if tc.newerFirst {
				before := readBeadsIssue(t, d, id)
				result, events := apply(older)
				assert.Equal(t, 1, result.Unchanged)
				assert.Empty(t, events)
				assert.Equal(t, before, readBeadsIssue(t, d, id))
				after, err := d.ImportMappingBySource(ctx, p.ID, "beads", "issue", tc.name)
				require.NoError(t, err)
				assert.Equal(t, mapping.SourceSnapshot, after.SourceSnapshot)
				return
			}

			if tc.sourceUpdated {
				newer.UpdatedAt = ts.Add(time.Hour)
				want = expanded
			}
			apply(newer)
			assert.Equal(t, want, readBeadsIssue(t, d, id).Body, "import with sections after older command")
			newer.Body = changed
			apply(newer)
			assert.Equal(t, tc.wantLater, readBeadsIssue(t, d, id).Body, "source changed at the same timestamp")
		})
	}
	return nil
}

func readBeadsIssue(t *testing.T, d db.Storage, id int64) db.Issue {
	t.Helper()
	issue, err := d.IssueByID(t.Context(), id)
	require.NoError(t, err)
	return issue
}
