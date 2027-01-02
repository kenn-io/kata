package dbtest

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

func weeklyTask(t *testing.T, store db.Storage, project db.Project) db.Issue {
	t.Helper()
	ctx := t.Context()
	r, _, err := store.CreateRecurrence(ctx, db.CreateRecurrenceIn{ProjectID: project.ID, Actor: "worker", Rule: "FREQ=WEEKLY", DTStart: "2026-10-12", Timezone: "UTC", Template: db.RecurrenceTemplate{Title: "weekly report"}})
	require.NoError(t, err)
	first, err := store.MaterializeNext(ctx, r.ID, "2026-10-12", "worker")
	require.NoError(t, err)
	issue, err := store.IssueByID(ctx, first.NewIssueID)
	require.NoError(t, err)
	return issue
}

func checkPushedRecurrence(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "weekly")
	require.NoError(t, err)
	first := weeklyTask(t, store, p)
	_, err = store.EnableProjectFederation(ctx, p.ID, "worker")
	require.NoError(t, err)
	peer, err := uid.New()
	require.NoError(t, err)
	clock := time.Now().UnixMilli() + 1000
	event := func(issue db.Issue, reason string) db.RemoteEvent {
		clock++
		if reason == "open" {
			return NewRemoteEvent(t, p, &issue.UID, "issue.reopened", "worker", peer, clock, jsontext.Value(`{"reopened_at":"2026-10-19T12:00:00Z"}`))
		}
		return NewRemoteEvent(t, p, &issue.UID, "issue.closed", "worker", peer, clock, jsontext.Value(`{"reason":"`+reason+`","closed_at":"2026-10-19T12:00:00Z"}`))
	}
	var seq int64
	push := func(events ...db.RemoteEvent) db.FederationIngestResult {
		t.Helper()
		params := db.FederationIngestParams{ProjectID: p.ID, SpokeInstanceUID: peer}
		for _, e := range events {
			seq++
			params.Events = append(params.Events, db.FederationIngestEvent{Event: e, SourceEventID: seq})
		}
		result, err := store.IngestFederationEvents(ctx, params)
		require.NoError(t, err)
		return result
	}
	require.Len(t, push(event(first, "done"), event(first, "open")).Events, 2)
	done := event(first, "done")
	winner := NewRemoteEvent(t, p, &first.UID, "issue.closed", "winner", peer, clock+1, done.Payload)
	clock++
	result := push(winner, done)
	require.EqualValues(t, 2, result.Accepted)
	require.Len(t, result.Events, 4)
	for _, e := range result.Events {
		require.Contains(t, result.InsertedEventUIDs, e.UID)
	}
	second, err := store.IssueByUID(ctx, *result.Events[2].IssueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "winner", second.Author)
	require.Equal(t, "2026-10-26", *second.OccurrenceKey)
	_, generated, _, err := store.CloseIssueWithEvents(ctx, second.ID, "done", "worker", "", nil)
	require.NoError(t, err)
	third, err := store.IssueByUID(ctx, *generated[1].IssueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	before, err := store.GetRecurrenceByID(ctx, *first.RecurrenceID)
	require.NoError(t, err)
	require.Len(t, push(event(first, "open")).Events, 1)
	require.Len(t, push(event(first, "done")).Events, 1)
	require.Len(t, push(event(third, "wontfix")).Events, 1)
	after, err := store.GetRecurrenceByID(ctx, *first.RecurrenceID)
	require.NoError(t, err)
	require.Equal(t, before, after)

	// A losing close must not restart a completed series after an extension.
	patch := func(rule string) db.Recurrence {
		t.Helper()
		current, err := store.GetRecurrenceByID(ctx, *third.RecurrenceID)
		require.NoError(t, err)
		out, err := store.PatchRecurrence(ctx, db.PatchRecurrenceIn{RecurrenceID: current.ID, IfMatchRev: current.Revision, Actor: "worker", Update: db.RecurrenceUpdate{Rule: &rule}})
		require.NoError(t, err)
		return out.Recurrence
	}
	patch("FREQ=WEEKLY;COUNT=4")
	require.Len(t, push(event(third, "open")).Events, 1)
	late := event(third, "wontfix")
	require.Len(t, push(event(third, "done")).Events, 1)
	extended := patch("FREQ=WEEKLY;COUNT=5")
	require.Len(t, push(late).Events, 1)
	after, err = store.GetRecurrenceByID(ctx, extended.ID)
	require.NoError(t, err)
	require.Equal(t, extended, after)

	return nil
}

// checkPushedCloseBeforeSnapshot delivers a wontfix close older than the hub's
// own snapshot, whose done reason must not make that close advance the rule.
func checkPushedCloseBeforeSnapshot(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "snapshot-weekly")
	require.NoError(t, err)
	task := weeklyTask(t, store, p)
	patch := func(rule string) db.Recurrence {
		t.Helper()
		current, err := store.GetRecurrenceByID(ctx, *task.RecurrenceID)
		require.NoError(t, err)
		out, err := store.PatchRecurrence(ctx, db.PatchRecurrenceIn{RecurrenceID: current.ID, IfMatchRev: current.Revision, Actor: "worker", Update: db.RecurrenceUpdate{Rule: &rule}})
		require.NoError(t, err)
		return out.Recurrence
	}
	patch("FREQ=WEEKLY;COUNT=2")
	_, closed, _, err := store.CloseIssueWithEvents(ctx, task.ID, "done", "worker", "", nil)
	require.NoError(t, err)
	require.NotEmpty(t, closed)
	before := patch("FREQ=WEEKLY;COUNT=5")
	// The snapshot is dated after this edit, so the late close below precedes it.
	body := "edited after the close"
	_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: task.ID, Body: &body, Actor: "worker"})
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, p.ID, "worker")
	require.NoError(t, err)
	peer, err := uid.New()
	require.NoError(t, err)
	late := NewRemoteEvent(t, p, &task.UID, "issue.closed", "worker", peer, closed[0].HLCPhysicalMS, jsontext.Value(`{"reason":"wontfix","closed_at":"2026-10-19T12:00:00Z"}`))
	late.HLCCounter = closed[0].HLCCounter + 1
	late.ContentHash = RemoteEventHash(t, late)
	result, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: p.ID, SpokeInstanceUID: peer, Events: []db.FederationIngestEvent{{Event: late, SourceEventID: 1}}})
	require.NoError(t, err)
	require.EqualValues(t, 1, result.Accepted)
	stored, err := store.IssueByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "done", *stored.ClosedReason)
	after, err := store.GetRecurrenceByID(ctx, before.ID)
	require.NoError(t, err)
	require.Equal(t, before, after)
	return nil
}

func checkAdoptedRecurrence(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "adopted")
	require.NoError(t, err)
	issue := weeklyTask(t, store, p)
	hub, err := uid.New()
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:7373", HubProjectID: 42, HubProjectUID: hub, ReplayHorizonEventID: 1, PushEnabled: true, Enabled: true, Actor: "member"})
	require.NoError(t, err)
	_, events, _, err := store.CloseIssueWithEvents(ctx, issue.ID, "done", "worker", "", nil)
	require.NoError(t, err)
	require.Len(t, events, 3)
	issue, err = store.IssueByUID(ctx, *events[1].IssueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "member", issue.Author)
	rule, err := store.GetRecurrenceByID(ctx, *issue.RecurrenceID)
	require.NoError(t, err)
	_, err = store.SoftDeleteRecurrence(ctx, db.SoftDeleteRecurrenceIn{RecurrenceID: rule.ID, IfMatchRev: rule.Revision, Actor: "worker"})
	return err
}

func checkRelayedRecurrence(t *testing.T, store db.Storage) error {
	project, peer, offer := relayOffers(t, store, "relay-weekly")
	issue := weeklyTask(t, store, project)
	event := NewRemoteEvent(t, project, &issue.UID, "issue.closed", "relay-member", peer, time.Now().UnixMilli()+1000, jsontext.Value(`{"reason":"done","closed_at":"2026-10-19T12:00:00Z"}`))
	accepted, err := offer(1, event)
	require.NoError(t, err)
	require.Len(t, accepted.InsertedEvents, 3)
	require.Equal(t, "recurrence.materialized", accepted.InsertedEvents[2].Type)
	ctx := t.Context()
	middle, err := store.CreateProject(ctx, "middle-weekly")
	require.NoError(t, err)
	local := weeklyTask(t, store, middle)
	root, err := uid.New()
	require.NoError(t, err)
	binding, err := uid.New()
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: middle.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: middle.UID, Actor: "relay-member", PushEnabled: true, Enabled: true})
	require.NoError(t, err)
	child, forward := relayChildOffers(t, store, middle, root, binding)
	closeEvent := NewRemoteEvent(t, middle, &local.UID, "issue.closed", "relay-member", child, time.Now().UnixMilli()+1000, event.Payload)
	result, err := forward(1, closeEvent)
	require.NoError(t, err)
	require.Equal(t, []string{closeEvent.EventUID}, result.InsertedEventUIDs)
	return nil
}
