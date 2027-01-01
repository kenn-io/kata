package importtest

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/uid"
)

func checkBeadsImportDates(t *testing.T, d db.Storage) error {
	t.Helper()
	ctx := t.Context()
	p, err := d.CreateProject(ctx, "beads")
	require.NoError(t, err)
	ts := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	schedule := ts.Add(time.Hour).Format(time.RFC3339)
	deadline := "2026-05-10T10:00:00Z"
	local := "2026-06-01T10:00:00Z"
	moved := "2026-07-01T10:00:00Z"
	empty := ""
	fullBody := "Description\n\nDesign"
	batch := db.ImportBatchParams{ProjectID: p.ID, Source: "beads", SourceOwnsContent: true, Actor: "importer", Items: []db.ImportItem{
		{ExternalID: "task", Title: "Task", Body: fullBody, Author: "alice", Status: "open", CreatedAt: ts, UpdatedAt: ts, ScheduledOn: &schedule, DeadlineOn: &deadline},
	}}
	item := &batch.Items[0]
	apply := func(status string) []db.Event {
		t.Helper()
		result, events, err := d.ImportBatch(ctx, batch)
		require.NoError(t, err)
		require.Equal(t, status, result.Items[0].Status)
		return events
	}
	events := apply("created")
	require.Len(t, events, 1)
	assert.Equal(t, "issue.created", events[0].Type)
	var payload db.IssueDocumentPayload
	require.NoError(t, json.Unmarshal([]byte(events[0].Payload), &payload))
	mapping, err := d.ImportMappingBySource(ctx, p.ID, "beads", "issue", "task")
	require.NoError(t, err)
	id := *mapping.IssueID
	check := func(scheduled, due string) db.Issue {
		t.Helper()
		issue, err := d.IssueByID(ctx, id)
		require.NoError(t, err)
		var dates map[string]string
		require.NoError(t, json.Unmarshal([]byte(issue.Metadata), &dates))
		assert.Equal(t, scheduled, dates["scheduled_on"])
		assert.Equal(t, due, dates["deadline_on"])
		return issue
	}
	issue := check(schedule, deadline)
	assert.True(t, ts.Equal(issue.UpdatedAt))
	assert.JSONEq(t, string(issue.Metadata), string(payload.Metadata))
	assert.Empty(t, apply("unchanged"))

	item.Title = "Renamed"
	item.UpdatedAt = ts.Add(30 * time.Second)
	nextDeadline := "2026-05-11T10:00:00Z"
	item.DeadlineOn = &nextDeadline
	events = apply("updated")
	require.Len(t, events, 2)
	assert.Equal(t, "issue.updated", events[0].Type)
	assert.Equal(t, "issue.metadata_updated", events[1].Type)
	updated := check(schedule, nextDeadline)
	assert.Equal(t, item.Title, updated.Title)
	assert.Equal(t, issue.Revision+1, updated.Revision)
	folded, err := dbtest.FoldProjectIssues(ctx, d, p.ID)
	require.NoError(t, err)
	assert.Equal(t, updated.UpdatedAt.UTC().Format(db.EventTimestampFormat), folded.Issues[updated.UID].UpdatedAt)
	assert.JSONEq(t, string(updated.Metadata), string(folded.IssueMetadata[updated.UID]))

	edit := func() {
		t.Helper()
		_, err := d.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: id, Actor: "local", Patch: map[string]jsontext.Value{"deadline_on": jsontext.Value(`"` + local + `"`)}})
		require.NoError(t, err)
	}
	edit()
	assert.Empty(t, apply("unchanged"))
	check(schedule, local)
	item.DeadlineOn = &moved
	events = apply("updated")
	require.Len(t, events, 1)
	assert.Equal(t, "issue.metadata_updated", events[0].Type)
	check(schedule, moved)
	// An older command omits the dates and body sections even when Beads changed.
	item.ScheduledOn, item.DeadlineOn = nil, nil
	item.UpdatedAt = ts.Add(time.Minute)
	item.Title, item.Body = "Renamed again", "Description"
	apply("updated")
	issue = check(schedule, moved)
	assert.Equal(t, item.Title, issue.Title)
	assert.Equal(t, fullBody, issue.Body)
	// A body edited here must not hide the Beads text that command left out.
	edited := "Local notes"
	_, _, _, err = d.EditIssue(ctx, db.EditIssueParams{IssueID: id, Body: &edited, Actor: "local"})
	require.NoError(t, err)
	edit()
	item.ScheduledOn, item.DeadlineOn = &empty, &empty
	item.Body = "New description\n\nDesign"
	apply("updated")
	assert.Equal(t, item.Body, check("", local).Body)
	// Now the Beads text is in, so a later local edit stays.
	_, _, _, err = d.EditIssue(ctx, db.EditIssueParams{IssueID: id, Body: &edited, Actor: "local"})
	require.NoError(t, err)
	apply("unchanged")
	assert.Equal(t, edited, check("", local).Body)
	item.DeadlineOn = &deadline
	apply("updated")
	check("", deadline)
	item.UpdatedAt = ts
	item.DeadlineOn = &moved
	apply("unchanged")
	check("", deadline)
	_, _, _, err = d.SoftDeleteIssue(ctx, id, "alice", "")
	require.NoError(t, err)
	item.UpdatedAt = ts.Add(2 * time.Minute)
	apply("updated")
	restored, _, _, err := d.RestoreIssue(ctx, id, "alice")
	require.NoError(t, err)
	assert.JSONEq(t, `{"deadline_on":"2026-05-10T10:00:00Z"}`, string(restored.Metadata))
	apply("updated")
	check("", moved)

	item.ExternalID = "legacy"
	item.DeadlineOn, item.ScheduledOn = nil, nil
	apply("created")
	mapping, err = d.ImportMappingBySource(ctx, p.ID, "beads", "issue", "legacy")
	require.NoError(t, err)
	id = *mapping.IssueID
	edit()
	item.DeadlineOn, item.ScheduledOn = &deadline, &schedule
	apply("updated")
	check(schedule, local)
	item.DeadlineOn = &moved
	apply("updated")
	check(schedule, moved)
	return nil
}

func checkBeadsReimport(t *testing.T, d db.Storage) error {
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

func checkBeadsReimportExpandedBody(t *testing.T, d db.Storage) error {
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

// checkBeadsReimportAfterSyncedReopen covers a reopen made on another computer.
// It arrives with the issue UID only, without this store's issue number.
func checkBeadsReimportAfterSyncedReopen(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "beads-synced-reopen")
	require.NoError(t, err)
	origin, err := uid.New()
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	grant, err := store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: origin, ProjectID: &project.ID, Actor: "worker", Capabilities: "pull,push"})
	require.NoError(t, err)

	at := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	batch := db.ImportBatchParams{ProjectID: project.ID, Source: "beads", Actor: "importer", SourceOwnsContent: true,
		Items: []db.ImportItem{{ExternalID: "bd-1", Title: "Task", Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at}}}
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	mapping, err := store.ImportMappingBySource(ctx, project.ID, batch.Source, "issue", "bd-1")
	require.NoError(t, err)
	_, closed, _, err := store.CloseIssue(ctx, *mapping.IssueID, "done", "alice", "Finished the task", nil)
	require.NoError(t, err)

	reopened := dbtest.NewRemoteEvent(t, project, closed.IssueUID, "issue.reopened", "worker", origin, closed.HLCPhysicalMS+1, jsontext.Value(`{}`))
	reopened.CreatedAt = closed.CreatedAt.Add(time.Millisecond)
	reopened.ContentHash = dbtest.RemoteEventHash(t, reopened)
	_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: project.ID, FederationEnrollmentID: grant.Enrollment.ID, SpokeInstanceUID: origin, BoundActor: "worker", Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: reopened}}})
	require.NoError(t, err)

	closedAt := at.Add(time.Minute)
	item := &batch.Items[0]
	item.Status, item.ClosedReason, item.ClosedAt, item.UpdatedAt = "closed", new("done"), &closedAt, closedAt
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	issue, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	require.Equal(t, "open", issue.Status, "a reopen after the Beads close keeps the issue open")
	return nil
}
