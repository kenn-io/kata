package dbtest

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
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
	batch := db.ImportBatchParams{ProjectID: p.ID, Source: "beads", SourceOwnsContent: true, Actor: "importer", Items: []db.ImportItem{
		{ExternalID: "task", Title: "Task", Author: "alice", Status: "open", CreatedAt: ts, UpdatedAt: ts, ScheduledOn: &schedule, DeadlineOn: &deadline},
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
	folded, err := foldProjectIssues(ctx, d, p.ID)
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
	item.ScheduledOn, item.DeadlineOn = nil, nil
	item.UpdatedAt = ts.Add(time.Minute)
	apply("updated")
	check(schedule, moved)
	edit()
	item.ScheduledOn, item.DeadlineOn = &empty, &empty
	apply("updated")
	check("", local)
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
