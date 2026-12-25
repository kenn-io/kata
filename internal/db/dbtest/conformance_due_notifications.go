package dbtest

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/uid"
)

func checkDueNotificationTimezones(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "planning-timezone-project")
	require.NoError(t, err)
	readMetadata := func(t *testing.T, issueID int64) map[string]jsontext.Value {
		t.Helper()
		got, err := store.IssueByID(ctx, issueID)
		require.NoError(t, err)
		var values map[string]jsontext.Value
		require.NoError(t, json.Unmarshal([]byte(got.Metadata), &values))
		return values
	}
	for _, test := range []struct {
		name, field, value, recurrenceTimezone, issueTimezone, now string
		wantDue                                                    bool
	}{
		{"scheduled recurrence fallback", "scheduled_on", "2026-09-16T09:00", "America/Los_Angeles", "", "2026-09-16T10:00:00Z", false},
		{"deadline daemon fallback", "deadline_on", "2026-09-16T09:00", "America/Los_Angeles", "", "2026-09-16T10:00:00Z", true},
		{"deadline not early", "deadline_on", "2026-09-16T09:00", "Asia/Tokyo", "", "2026-09-16T08:00:00Z", false},
		{"deadline date daemon fallback", "deadline_on", "2026-09-16", "America/Los_Angeles", "", "2026-09-16T01:00:00Z", true},
		{"deadline date not early", "deadline_on", "2026-09-16", "Asia/Tokyo", "", "2026-09-15T23:00:00Z", false},
		{"deadline issue override", "deadline_on", "2026-09-16T09:00", "Asia/Tokyo", "America/Los_Angeles", "2026-09-16T10:00:00Z", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: test.name, Author: "worker-a",
			})
			require.NoError(t, err)
			_, err = store.CreateRecurrenceForIssue(ctx, db.CreateRecurrenceForIssueIn{
				IssueID: issue.ID,
				Recurrence: db.CreateRecurrenceIn{
					ProjectID: project.ID, Actor: "worker-a", Rule: "FREQ=DAILY",
					DTStart: "2026-09-16", Timezone: test.recurrenceTimezone,
					Template: db.RecurrenceTemplate{Title: test.name},
				},
			})
			require.NoError(t, err)
			patch := map[string]jsontext.Value{
				"scheduled_on": jsontext.Value(`null`),
				"timezone":     jsontext.Value(`null`),
			}
			patch[test.field], err = json.Marshal(test.value)
			require.NoError(t, err)
			if test.issueTimezone != "" {
				patch["timezone"], err = json.Marshal(test.issueTimezone)
				require.NoError(t, err)
			}
			_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
				IssueID: issue.ID, Actor: "worker-a", Patch: patch,
			})
			require.NoError(t, err)
			now, err := time.Parse(time.RFC3339, test.now)
			require.NoError(t, err)
			_, err = store.ReconcileDueNotification(ctx, db.ReconcileDueNotificationIn{
				IssueID: issue.ID, Now: now, DefaultTimezone: "UTC",
			})
			require.NoError(t, err)
			values := readMetadata(t, issue.ID)
			_, notified := values[notification.MetadataKey("worker-a")]
			assert.Equal(t, test.wantDue, notified)
		})
	}
	for _, field := range []string{"scheduled_on", "deadline_on"} {
		for _, clear := range []string{"system withdrawal", "manual clear"} {
			t.Run(field+"/"+clear, func(t *testing.T) {
				issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: project.ID, Title: field + " " + clear, Author: "worker-a",
					Metadata: map[string]jsontext.Value{
						field:      jsontext.Value(`"2026-09-16T09:00:00"`),
						"timezone": jsontext.Value(`"Europe/Paris"`),
					},
				})
				require.NoError(t, err)
				key := notification.MetadataKey("worker-a")
				want := `{"from":"system","message":"Scheduled date reached: 2026-09-16T09:00:00"}`
				if field == "deadline_on" {
					want = `{"from":"system","message":"Deadline reached: 2026-09-16T09:00:00"}`
				}
				reconcile := func(now time.Time, wantChanged, wantRequest bool) {
					t.Helper()
					out, err := store.ReconcileDueNotification(ctx, db.ReconcileDueNotificationIn{
						IssueID: issue.ID, Now: now, DefaultTimezone: "UTC",
					})
					require.NoError(t, err)
					assert.Equal(t, wantChanged, out.Changed)
					values := readMetadata(t, issue.ID)
					if wantRequest {
						require.JSONEq(t, want, string(values[key]), "at %s", now)
					} else {
						require.NotContains(t, values, key, "at %s", now)
					}
				}

				dueUTC := time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC)
				before := dueUTC.Add(-time.Hour) // Already past 09:00 in Paris.
				reconcile(before, true, true)
				unread := clear == "system withdrawal"
				if !unread {
					_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
						IssueID: issue.ID, Actor: "worker-a",
						Patch: map[string]jsontext.Value{key: jsontext.Value(`null`)},
					})
					require.NoError(t, err)
				}
				_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
					IssueID: issue.ID, Actor: "worker-a",
					Patch: map[string]jsontext.Value{"timezone": jsontext.Value(`"UTC"`)},
				})
				require.NoError(t, err)
				reconcile(before, unread, false)
				reconcile(dueUTC, unread, unread)
				reconcile(dueUTC.Add(time.Minute), false, unread)
			})
		}
	}
	return nil
}

func checkDueNotificationFederatedClear(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	hub, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, hub.ID, "operator")
	require.NoError(t, err)
	spokeUID, err := uid.New()
	require.NoError(t, err)
	issueUID, err := uid.New()
	require.NoError(t, err)
	key := notification.MetadataKey("worker-a")
	value := `{"from":"system","message":"Scheduled date reached: 2026-09-16"}`
	created := NewRemoteEvent(t, hub, &issueUID, "issue.created", "worker-a", spokeUID, 300,
		IssueDocument(t, issueUID, jsontext.Value(`{"uid":"`+issueUID+`","title":"Scheduled work","author":"worker-a","status":"open",`+
			`"metadata":{"scheduled_on":"2026-09-16","`+key+`":`+value+`},"created_at":"2026-09-16T00:00:00Z"}`)))
	cleared := NewRemoteEvent(t, hub, &issueUID, "issue.metadata_updated", "worker-a", spokeUID, 301,
		jsontext.Value(`{"diff":{"`+key+`":{"from":`+value+`,"to":null}},"revision_new":2,"updated_at":"2026-09-16T01:00:00Z"}`))
	_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID: hub.ID, SpokeInstanceUID: spokeUID, BoundActor: "worker-a",
		Events: []db.FederationIngestEvent{
			{SourceEventID: 1, Event: created},
			{SourceEventID: 2, Event: cleared},
		},
	})
	require.NoError(t, err)
	events, err := store.EventsByUIDs(ctx, hub.ID, []string{cleared.EventUID})
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Nil(t, events[0].IssueID)
	require.Equal(t, &issueUID, events[0].IssueUID)
	issue, err := store.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	var values map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(issue.Metadata), &values))
	require.NotContains(t, values, key)
	_, err = store.ReconcileDueNotification(ctx, db.ReconcileDueNotificationIn{
		IssueID: issue.ID, Now: time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC), DefaultTimezone: "UTC",
	})
	require.NoError(t, err)
	issue, err = store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(issue.Metadata), &values))
	assert.NotContains(t, values, key, "a federated acknowledgment must keep the inbox clear")
	return nil
}

func checkDueNotifications(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "due-notification-project")
	if err != nil {
		return fmt.Errorf("create due notification project: %w", err)
	}
	owner := "worker-a"
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "Start scheduled work",
		Author:    "coordinator",
		Owner:     &owner,
		Metadata: map[string]jsontext.Value{
			"scheduled_on": jsontext.Value(`"2026-09-16T09:00"`),
		},
	})
	if err != nil {
		return fmt.Errorf("create due notification issue: %w", err)
	}

	now := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	_, err = store.ListDueNotificationIssueIDs(ctx, now)
	if err != nil {
		return fmt.Errorf("list due notification candidates: %w", err)
	}

	out, err := store.ReconcileDueNotification(selection.WithRequest(ctx, "worker-1"), db.ReconcileDueNotificationIn{
		IssueID: issue.ID, Now: now, DefaultTimezone: "UTC",
	})
	if err != nil {
		return fmt.Errorf("reconcile due notification: %w", err)
	}
	require.True(t, out.Changed)
	require.NotNil(t, out.Event)
	assert.Equal(t, "issue.metadata_updated", out.Event.Type)
	assert.Equal(t, "system", out.Event.Actor)
	assert.NotContains(t, out.Event.Payload, "attributed_teammate")

	got, err := store.IssueByID(ctx, issue.ID)
	if err != nil {
		return fmt.Errorf("read reconciled issue: %w", err)
	}
	var values map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(got.Metadata), &values))
	assert.JSONEq(t,
		`{"from":"system","message":"Scheduled date reached: 2026-09-16T09:00"}`,
		string(values[notification.MetadataKey(owner)]),
	)

	out, err = store.ReconcileDueNotification(ctx, db.ReconcileDueNotificationIn{
		IssueID: issue.ID, Now: now, DefaultTimezone: "UTC",
	})
	if err != nil {
		return fmt.Errorf("repeat due notification reconciliation: %w", err)
	}
	assert.False(t, out.Changed)
	assert.Nil(t, out.Event)

	planned, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Planned in the page", Author: "coordinator",
	})
	require.NoError(t, err)
	for _, step := range []struct {
		actor, date string
		wantRequest bool
	}{
		{notification.WebActor, `"2026-09-15"`, false},
		{"coordinator", `"2026-09-16"`, true},
	} {
		_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
			IssueID: planned.ID, Actor: step.actor,
			Patch: map[string]jsontext.Value{"scheduled_on": jsontext.Value(step.date)},
		})
		require.NoError(t, err)
		out, err = store.ReconcileDueNotification(ctx, db.ReconcileDueNotificationIn{
			IssueID: planned.ID, Now: now, DefaultTimezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, step.wantRequest, out.Changed, "scheduled_on set by %s", step.actor)
	}

	key := notification.MetadataKey("coordinator")
	stale, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Rescheduled work", Author: "coordinator",
		Metadata: map[string]jsontext.Value{
			"scheduled_on": jsontext.Value(`"2026-09-18"`),
			key: jsontext.Value(
				`{"from":"system","message":"Scheduled date reached: 2026-09-16"}`,
			),
		},
	})
	if err != nil {
		return fmt.Errorf("create stale due notification issue: %w", err)
	}
	out, err = store.ReconcileDueNotification(ctx, db.ReconcileDueNotificationIn{
		IssueID:         stale.ID,
		Now:             time.Date(2026, 9, 17, 10, 0, 0, 0, time.UTC),
		DefaultTimezone: "UTC",
	})
	if err != nil {
		return fmt.Errorf("clear stale due notification: %w", err)
	}
	require.True(t, out.Changed)

	got, err = store.IssueByID(ctx, stale.ID)
	if err != nil {
		return fmt.Errorf("read stale due notification issue: %w", err)
	}
	values = nil
	require.NoError(t, json.Unmarshal([]byte(got.Metadata), &values))
	_, exists := values[key]
	assert.False(t, exists)
	return nil
}

func checkScheduledReached(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "scheduled-reached-project")
	require.NoError(t, err)
	owner := "worker-a"
	manual := `{"from":"coordinator","message":"Please review"}`
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Start scheduled work", Author: "coordinator", Owner: &owner,
		Metadata: map[string]jsontext.Value{
			"scheduled_on":                  jsontext.Value(`"2026-09-16T09:00"`),
			notification.MetadataKey(owner): jsontext.Value(manual),
		},
	})
	require.NoError(t, err)
	var floor time.Time
	reconcile := func(issueID int64, now time.Time) db.ReconcileDueNotificationOut {
		t.Helper()
		out, err := store.ReconcileDueNotification(ctx, db.ReconcileDueNotificationIn{
			IssueID: issueID, Now: now, DefaultTimezone: "UTC", ScheduledReachedFloor: &floor,
		})
		require.NoError(t, err)
		return out
	}

	out := reconcile(issue.ID, time.Date(2026, 9, 16, 8, 59, 0, 0, time.UTC))
	assert.False(t, out.Changed)
	assert.Nil(t, out.Reached, "a future date is not reached")

	now := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	out = reconcile(issue.ID, now)
	require.True(t, out.Changed)
	assert.Nil(t, out.Event, "an occupied inbox slot suppresses only the notification")
	require.NotNil(t, out.Reached)
	assert.Equal(t, "issue.scheduled_reached", out.Reached.Type)
	assert.Equal(t, "system", out.Reached.Actor)
	require.NotNil(t, out.Reached.IssueUID)
	assert.Equal(t, issue.UID, *out.Reached.IssueUID)
	assert.JSONEq(t,
		`{"field":"scheduled_on","value":"2026-09-16T09:00","timezone":"UTC","instant":"2026-09-16T09:00:00Z"}`,
		out.Reached.Payload)
	stored, err := store.EventsByUIDs(ctx, project.ID, []string{out.Reached.UID})
	require.NoError(t, err)
	require.Len(t, stored, 1)
	got, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	assert.Equal(t, issue.Revision, got.Revision, "reaching a date does not edit the issue")

	out = reconcile(issue.ID, now.Add(time.Hour))
	assert.False(t, out.Changed)
	assert.Nil(t, out.Reached, "a reached value is recorded once")

	_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: issue.ID, Actor: "coordinator",
		Patch: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-09-16"`)},
	})
	require.NoError(t, err)
	out = reconcile(issue.ID, now)
	require.NotNil(t, out.Reached, "a rescheduled value is reached again")
	assert.Contains(t, out.Reached.Payload, `"value":"2026-09-16"`)

	invalid, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Unaddressable scheduled work", Author: "bad\nactor",
		Metadata: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-09-16"`)},
	})
	require.NoError(t, err)
	out, err = store.ReconcileDueNotification(ctx, db.ReconcileDueNotificationIn{
		IssueID: invalid.ID, Now: now, DefaultTimezone: "UTC", ScheduledReachedFloor: &floor,
	})
	require.NoError(t, err)
	require.Error(t, out.NotificationErr)
	require.NotNil(t, out.Reached, "an invalid inbox recipient does not block the reached event")
	assert.Nil(t, out.Event)
	out = reconcile(invalid.ID, now)
	assert.Nil(t, out.Reached, "the reached event is still recorded once")

	closed, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Closed scheduled work", Author: "coordinator",
		Metadata: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-09-16"`)},
	})
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, closed.ID, "done", "coordinator", "", nil)
	require.NoError(t, err)
	out = reconcile(closed.ID, now)
	assert.False(t, out.Changed)
	assert.Nil(t, out.Reached, "a closed issue is not reached")
	return nil
}

// checkScheduledReachedFloor pins that the first sweep's floor persists and
// that only schedules reached or set after it record issue.scheduled_reached.
// Floors are taken from stored event times, so no wall-clock ordering is assumed.
func checkScheduledReachedFloor(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "scheduled-floor-project")
	require.NoError(t, err)
	reconcile := func(issueID int64, now time.Time, floor *time.Time) db.ReconcileDueNotificationOut {
		t.Helper()
		out, err := store.ReconcileDueNotification(ctx, db.ReconcileDueNotificationIn{
			IssueID: issueID, Now: now, DefaultTimezone: "UTC", ScheduledReachedFloor: floor,
		})
		require.NoError(t, err)
		return out
	}

	historic, created, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Overdue before upgrade", Author: "coordinator",
		Metadata: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2020-01-01"`)},
	})
	require.NoError(t, err)
	first := created.CreatedAt.Add(time.Millisecond)
	floor, err := store.EnsureScheduledReachedFloor(ctx, first)
	require.NoError(t, err)
	assert.True(t, first.Equal(floor), "the first sweep sets the floor")
	again, err := store.EnsureScheduledReachedFloor(ctx, first.Add(time.Hour))
	require.NoError(t, err)
	assert.True(t, first.Equal(again), "a later sweep keeps the stored floor")

	now := floor.Add(time.Minute)
	out := reconcile(historic.ID, now, &floor)
	assert.Nil(t, out.Reached, "a schedule overdue before the floor stays silent")
	assert.True(t, out.Changed, "the inbox request is still delivered")
	require.NotNil(t, out.Event)

	patched, err := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: historic.ID, Actor: "coordinator",
		Patch: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2020-01-02"`)},
	})
	require.NoError(t, err)
	editFloor := patched.Event.CreatedAt
	out = reconcile(historic.ID, now, nil)
	assert.Nil(t, out.Reached, "a sweep without a floor records no reached schedule")
	out = reconcile(historic.ID, now, &editFloor)
	require.NotNil(t, out.Reached, "a past date set at or after the floor is reached")
	assert.Contains(t, out.Reached.Payload, `"value":"2020-01-02"`)

	upcoming, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Scheduled after upgrade", Author: "coordinator",
		Metadata: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2099-01-01"`)},
	})
	require.NoError(t, err)
	out = reconcile(upcoming.ID, time.Date(2099, 1, 1, 0, 1, 0, 0, time.UTC), &floor)
	require.NotNil(t, out.Reached, "a date reached after the floor is recorded")

	behaviorNow := time.Now().UTC().Add(24 * time.Hour)
	snapshotProject, err := store.CreateProject(ctx, "scheduled-snapshot-project")
	require.NoError(t, err)
	snapshotIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: snapshotProject.ID, Title: "Schedule copied by federation", Author: "coordinator",
	})
	require.NoError(t, err)
	_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: snapshotIssue.ID, Actor: "coordinator",
		Patch: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2020-02-01"`)},
	})
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, snapshotProject.ID, "coordinator")
	require.NoError(t, err)
	out = reconcile(snapshotIssue.ID, behaviorNow, &floor)
	require.NotNil(t, out.Reached, "a federation snapshot that copies the current schedule preserves its post-floor assignment")
	assert.Contains(t, out.Reached.Payload, `"value":"2020-02-01"`)

	delayedProject, err := store.CreateProject(ctx, "scheduled-delayed-edit-project")
	require.NoError(t, err)
	delayedIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: delayedProject.ID, Title: "Schedule with delayed history", Author: "coordinator",
	})
	require.NoError(t, err)
	olderEdit, err := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: delayedIssue.ID, Actor: "coordinator",
		Patch: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2020-02-02"`)},
	})
	require.NoError(t, err)
	newerEdit, err := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: delayedIssue.ID, Actor: "coordinator",
		Patch: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2020-02-03"`)},
	})
	require.NoError(t, err)
	delayed := NewRemoteEvent(t, delayedProject, &delayedIssue.UID, "issue.metadata_updated", "peer-agent",
		"00000000000000000000000077", olderEdit.Event.HLCPhysicalMS, jsontext.Value(olderEdit.Event.Payload))
	delayed.HLCCounter = olderEdit.Event.HLCCounter
	delayed.CreatedAt = olderEdit.Event.CreatedAt
	delayed.ContentHash = RemoteEventHash(t, delayed)
	require.True(t,
		olderEdit.Event.HLCPhysicalMS < newerEdit.Event.HLCPhysicalMS ||
			(olderEdit.Event.HLCPhysicalMS == newerEdit.Event.HLCPhysicalMS && olderEdit.Event.HLCCounter < newerEdit.Event.HLCCounter),
		"local metadata edits must have increasing HLC values",
	)
	inserted, err := store.InsertRemoteEvent(ctx, delayedProject.ID, delayed)
	require.NoError(t, err)
	require.True(t, inserted)
	out = reconcile(delayedIssue.ID, behaviorNow, &floor)
	require.NotNil(t, out.Reached, "a delayed older edit must not replace the newer HLC-winning assignment")
	assert.Contains(t, out.Reached.Payload, `"value":"2020-02-03"`)

	recurrenceProject, err := store.CreateProject(ctx, "scheduled-recurrence-project")
	require.NoError(t, err)
	recurrenceIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: recurrenceProject.ID, Title: "Schedule assigned by recurrence", Author: "coordinator",
	})
	require.NoError(t, err)
	_, err = store.CreateRecurrenceForIssue(ctx, db.CreateRecurrenceForIssueIn{
		IssueID: recurrenceIssue.ID,
		Recurrence: db.CreateRecurrenceIn{
			ProjectID: recurrenceProject.ID, Actor: "coordinator", Rule: "FREQ=DAILY",
			DTStart: "2020-02-04", Timezone: "UTC", Template: db.RecurrenceTemplate{Title: "Scheduled follow-up"},
		},
	})
	require.NoError(t, err)
	out = reconcile(recurrenceIssue.ID, behaviorNow, &floor)
	require.NotNil(t, out.Reached, "attaching a recurrence records the reached event for its already-past first occurrence")
	assert.Contains(t, out.Reached.Payload, `"value":"2020-02-04"`)
	return nil
}

func checkDueNotificationCandidates(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "candidate-project")
	require.NoError(t, err)
	now := time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC)
	cutoff := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	notificationKey := notification.MetadataKey("worker-a")
	automatic, err := notification.MarshalSystem(notification.Scheduled, "2020-01-01")
	require.NoError(t, err)
	for _, test := range []struct {
		name, raw       string
		now             time.Time
		listed, settled bool
	}{
		{"future date", `{"scheduled_on":"2099-01-01"}`, now, false, false},
		{"future local time", `{"scheduled_on":"2099-01-01T09:00"}`, now, false, false},
		{"future instant", `{"scheduled_on":"2099-01-01T09:00:00Z"}`, now, false, false},
		{"future deadline", `{"deadline_on":"2099-01-01"}`, now, false, false},
		{"36-hour date boundary", `{"scheduled_on":"2026-09-17","timezone":"Etc/GMT+12"}`, now, false, false},
		{"manual notification", fmt.Sprintf(`{%q:{"from":"reviewer","message":"Please review"}}`, notificationKey), now, false, false},
		{"due east of UTC", `{"scheduled_on":"2026-09-16T14:00","timezone":"Pacific/Kiritimati"}`, now, true, false},
		{"stale automatic notification", fmt.Sprintf(`{"scheduled_on":"2099-01-01",%q:%s}`, notificationKey, automatic), now, true, false},
		{"delivered overdue", `{"scheduled_on":"2020-01-01"}`, now, true, true},
		{"zoned date at cutoff", `{"scheduled_on":"2026-09-17[Pacific/Kiritimati]"}`, cutoff, true, false},
		{"far future schedule at cutoff", `{"scheduled_on":"2026-09-17T23:00:00Z"}`, cutoff, false, false},
		{"far future deadline at cutoff", `{"deadline_on":"2026-09-17T23:00:00Z"}`, cutoff, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var values map[string]jsontext.Value
			require.NoError(t, json.Unmarshal([]byte(test.raw), &values))
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: test.name, Author: "worker-a", Metadata: values,
			})
			require.NoError(t, err)
			floor := time.Time{}
			in := db.ReconcileDueNotificationIn{IssueID: issue.ID, Now: test.now, DefaultTimezone: "UTC", ScheduledReachedFloor: &floor}
			if test.settled {
				out, err := store.ReconcileDueNotification(ctx, in)
				require.NoError(t, err)
				require.True(t, out.Changed)
			}
			ids, err := store.ListDueNotificationIssueIDs(ctx, test.now)
			require.NoError(t, err)
			if test.listed {
				assert.Contains(t, ids, issue.ID)
			} else {
				assert.NotContains(t, ids, issue.ID)
			}
			out, err := store.ReconcileDueNotification(ctx, in)
			require.NoError(t, err)
			if out.Changed {
				assert.Contains(t, ids, issue.ID, "every mutation must be a candidate")
			}
			if test.settled {
				assert.False(t, out.Changed, "settled schedules do not repeat")
			}
		})
	}
	return nil
}

func checkDueNotificationUnblocked(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "unblock-project")
	require.NoError(t, err)
	other, err := store.CreateProject(ctx, "Unblock Other Project")
	require.NoError(t, err)
	now := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	worker := "worker"
	optIn := map[string]jsontext.Value{"notify_on_unblock": jsontext.Value(`true`)}
	create := func(projectID int64, title string, metadata map[string]jsontext.Value) db.Issue {
		t.Helper()
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: projectID, Title: title, Author: "coordinator", Owner: &worker, Metadata: metadata,
		})
		require.NoError(t, err)
		return issue
	}
	block := func(blocker, blocked db.Issue) {
		t.Helper()
		_, err := store.CreateLink(ctx, db.CreateLinkParams{
			FromIssueID: blocker.ID, ToIssueID: blocked.ID, Type: "blocks", Author: "coordinator",
		})
		require.NoError(t, err)
	}
	reconcile := func(issue db.Issue) db.ReconcileDueNotificationOut {
		t.Helper()
		out, err := store.ReconcileDueNotification(ctx, db.ReconcileDueNotificationIn{
			IssueID: issue.ID, Now: now, DefaultTimezone: "UTC",
		})
		require.NoError(t, err)
		return out
	}
	candidate := func(issue db.Issue) bool {
		t.Helper()
		ids, err := store.ListDueNotificationIssueIDs(ctx, now)
		require.NoError(t, err)
		return slices.Contains(ids, issue.ID)
	}
	slot := func(issue db.Issue) (string, bool) {
		t.Helper()
		got, err := store.IssueByID(ctx, issue.ID)
		require.NoError(t, err)
		var values map[string]jsontext.Value
		require.NoError(t, json.Unmarshal([]byte(got.Metadata), &values))
		raw, ok := values[notification.MetadataKey(worker)]
		if !ok {
			return "", false
		}
		var value notification.Value
		require.NoError(t, json.Unmarshal(raw, &value))
		return value.Message, true
	}
	closeIssue := func(issue db.Issue) {
		t.Helper()
		_, _, _, err := store.CloseIssue(ctx, issue.ID, "done", "coordinator", "", nil)
		require.NoError(t, err)
	}
	// The request never names a blocker: readers of the blocked issue may not
	// see its id, project or closure.
	const unnamed = "No open blockers remain."

	lateProject, err := store.CreateProject(ctx, "unblock-late-project")
	require.NoError(t, err)
	lateBlocker := create(lateProject.ID, "late blocker, never touched", nil)

	blocked := create(project.ID, "blocked work", optIn)
	first := create(project.ID, "first blocker", nil)
	second := create(project.ID, "second blocker", nil)
	block(first, blocked)
	block(second, blocked)

	assert.False(t, candidate(blocked), "an issue with open blockers is not a candidate")
	assert.False(t, reconcile(blocked).Changed)

	closeIssue(first)
	assert.False(t, candidate(blocked), "one open blocker still blocks")
	assert.False(t, reconcile(blocked).Changed)
	_, ok := slot(blocked)
	assert.False(t, ok)

	closeIssue(second)
	require.True(t, candidate(blocked))
	out := reconcile(blocked)
	require.True(t, out.Changed)
	require.NotNil(t, out.Event)
	assert.Equal(t, "issue.metadata_updated", out.Event.Type)
	message, ok := slot(blocked)
	require.True(t, ok)
	assert.Equal(t, unnamed, message)
	// The request lists its blockers in the issue's project, and marks one in
	// another project, so reads can hide it from a caller denied one of them.
	listed := func(issues ...db.Issue) []string {
		var uids []string
		for _, issue := range issues {
			uids = append(uids, issue.UID)
		}
		slices.Sort(uids)
		return uids
	}
	blockers := func() []string {
		t.Helper()
		got, err := store.IssueByID(ctx, blocked.ID)
		require.NoError(t, err)
		var values map[string]jsontext.Value
		require.NoError(t, json.Unmarshal([]byte(got.Metadata), &values))
		return notification.IssueReferences(values[notification.MetadataKey(worker)])
	}
	assert.Equal(t, listed(first, second), blockers())
	assert.False(t, reconcile(blocked).Changed, "reconciling again writes nothing")

	// A new open blocker clears the unread request; its close sends a new one.
	third := create(other.ID, "cross-project blocker", nil)
	block(third, blocked)
	require.True(t, candidate(blocked), "a stale request must be cleaned up")
	require.True(t, reconcile(blocked).Changed)
	_, ok = slot(blocked)
	assert.False(t, ok)
	closeIssue(third)
	require.True(t, reconcile(blocked).Changed)
	message, ok = slot(blocked)
	require.True(t, ok)
	assert.Equal(t, unnamed, message)
	assert.Equal(t, append([]string{notification.OtherProjectBlocker}, listed(first, second)...), blockers(),
		"a cross-project blocker is marked without its UID")

	// Reopening the last blocker clears the unread request; closing it again
	// sends a new one.
	_, _, _, err = store.ReopenIssue(ctx, third.ID, "coordinator")
	require.NoError(t, err)
	require.True(t, reconcile(blocked).Changed)
	_, ok = slot(blocked)
	assert.False(t, ok)
	closeIssue(third)
	require.True(t, reconcile(blocked).Changed)
	message, ok = slot(blocked)
	require.True(t, ok)
	assert.Equal(t, unnamed, message)

	// A soft-deleted blocker no longer blocks.
	deletedBlocked := create(project.ID, "blocked by a deleted issue", optIn)
	doomed := create(project.ID, "doomed blocker", nil)
	block(doomed, deletedBlocked)
	assert.False(t, reconcile(deletedBlocked).Changed)
	_, _, _, err = store.SoftDeleteIssue(ctx, doomed.ID, "coordinator", "")
	require.NoError(t, err)
	require.True(t, reconcile(deletedBlocked).Changed)
	message, ok = slot(deletedBlocked)
	require.True(t, ok)
	assert.Equal(t, unnamed, message)

	// A blocker in an archived project no longer blocks.
	archivedBlocked := create(project.ID, "blocked by an archived project", optIn)
	archivedProject, err := store.CreateProject(ctx, "unblock-archived-project")
	require.NoError(t, err)
	archivedBlocker := create(archivedProject.ID, "archived blocker", nil)
	block(archivedBlocker, archivedBlocked)
	assert.False(t, reconcile(archivedBlocked).Changed)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: archivedProject.ID, Actor: "coordinator", Force: true})
	require.NoError(t, err)
	require.True(t, reconcile(archivedBlocked).Changed)
	message, ok = slot(archivedBlocked)
	require.True(t, ok)
	assert.Equal(t, unnamed, message)

	// A request a person cleared comes back after a later departure: the clear
	// precedes the departure event of the blocker that leaves last, whichever way
	// it leaves (project archived, native close, soft delete).
	clearByRecipient := func(issue db.Issue) {
		t.Helper()
		_, err := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
			IssueID: issue.ID, Actor: worker,
			Patch: map[string]jsontext.Value{notification.MetadataKey(worker): jsontext.Value("null")},
		})
		require.NoError(t, err)
	}
	// sentThenCleared returns an opted-in issue whose first blocker closed, whose
	// request was delivered, and which the recipient then cleared.
	sentThenCleared := func(title string) db.Issue {
		t.Helper()
		blockedIssue := create(project.ID, title, optIn)
		firstBlocker := create(project.ID, title+" first blocker", nil)
		block(firstBlocker, blockedIssue)
		closeIssue(firstBlocker)
		require.True(t, reconcile(blockedIssue).Changed)
		message, ok := slot(blockedIssue)
		require.True(t, ok)
		assert.Equal(t, unnamed, message)
		clearByRecipient(blockedIssue)
		_, ok = slot(blockedIssue)
		require.False(t, ok)
		assert.False(t, reconcile(blockedIssue).Changed, "a request the recipient cleared is not sent again")
		return blockedIssue
	}
	requestBack := func(issue db.Issue, why string) {
		t.Helper()
		require.True(t, reconcile(issue).Changed, why)
		message, ok := slot(issue)
		require.True(t, ok, why)
		assert.Equal(t, unnamed, message, why)
	}

	// Archived project: the project departs at its own event, after the clear.
	rankedBlocked := sentThenCleared("ranked by archive time")
	block(lateBlocker, rankedBlocked)
	assert.False(t, reconcile(rankedBlocked).Changed, "an open blocker blocks again")
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: lateProject.ID, Actor: "coordinator", Force: true})
	require.NoError(t, err)
	requestBack(rankedBlocked, "a later project archive sends the request again")

	// Native close.
	nativeBlocked := sentThenCleared("cleared, then a native close")
	nativeLate := create(project.ID, "native late blocker", nil)
	block(nativeLate, nativeBlocked)
	assert.False(t, reconcile(nativeBlocked).Changed)
	closeIssue(nativeLate)
	requestBack(nativeBlocked, "a later close sends the request again")

	// Soft delete.
	deleteBlocked := sentThenCleared("cleared, then a soft delete")
	deleteLate := create(project.ID, "delete late blocker", nil)
	block(deleteLate, deleteBlocked)
	assert.False(t, reconcile(deleteBlocked).Changed)
	_, _, _, err = store.SoftDeleteIssue(ctx, deleteLate.ID, "coordinator", "")
	require.NoError(t, err)
	requestBack(deleteBlocked, "a later soft delete sends the request again")

	// Removing the link to the open blocker leaves a closed one, so the issue is
	// unblocked; removing the only remaining link withdraws the request.
	unlinkBlocked := create(project.ID, "blocked, then unlinked", optIn)
	closedBlocker := create(project.ID, "closed blocker", nil)
	openBlocker := create(project.ID, "open blocker", nil)
	block(closedBlocker, unlinkBlocked)
	closeIssue(closedBlocker)
	openLink, err := store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: openBlocker.ID, ToIssueID: unlinkBlocked.ID, Type: "blocks", Author: "coordinator",
	})
	require.NoError(t, err)
	assert.False(t, candidate(unlinkBlocked))
	require.NoError(t, store.DeleteLinkByID(ctx, openLink.ID))
	require.True(t, candidate(unlinkBlocked))
	require.True(t, reconcile(unlinkBlocked).Changed)
	message, ok = slot(unlinkBlocked)
	require.True(t, ok)
	assert.Equal(t, unnamed, message)
	closedLink, err := store.LinkByEndpoints(ctx, closedBlocker.ID, unlinkBlocked.ID, "blocks")
	require.NoError(t, err)
	require.NoError(t, store.DeleteLinkByID(ctx, closedLink.ID))
	require.True(t, reconcile(unlinkBlocked).Changed, "an unread request is withdrawn when no blocker link remains")
	_, ok = slot(unlinkBlocked)
	assert.False(t, ok)
	assert.False(t, candidate(unlinkBlocked))

	// A request the system withdrew (a new blocker, then that link removed)
	// is written again; so is one withdrawn by an
	// opt-out when the issue opts in again. One the recipient cleared is not.
	withdrawBlocked := create(project.ID, "blocked, request withdrawn", optIn)
	withdrawClosed := create(project.ID, "withdraw closed blocker", nil)
	withdrawOpen := create(project.ID, "withdraw open blocker", nil)
	block(withdrawClosed, withdrawBlocked)
	closeIssue(withdrawClosed)
	require.True(t, reconcile(withdrawBlocked).Changed)
	message, ok = slot(withdrawBlocked)
	require.True(t, ok)
	assert.Equal(t, unnamed, message)
	withdrawLink, err := store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: withdrawOpen.ID, ToIssueID: withdrawBlocked.ID, Type: "blocks", Author: "coordinator",
	})
	require.NoError(t, err)
	require.True(t, reconcile(withdrawBlocked).Changed, "a new blocker withdraws the unread request")
	_, ok = slot(withdrawBlocked)
	assert.False(t, ok)
	require.NoError(t, store.DeleteLinkByID(ctx, withdrawLink.ID))
	require.True(t, reconcile(withdrawBlocked).Changed, "a withdrawn request is sent again once unblocked")
	message, ok = slot(withdrawBlocked)
	require.True(t, ok)
	assert.Equal(t, unnamed, message)
	setOptIn := func(issue db.Issue, value string) {
		t.Helper()
		_, err := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
			IssueID: issue.ID, Actor: "coordinator",
			Patch: map[string]jsontext.Value{"notify_on_unblock": jsontext.Value(value)},
		})
		require.NoError(t, err)
	}
	setOptIn(withdrawBlocked, "false")
	require.True(t, reconcile(withdrawBlocked).Changed, "opting out withdraws the unread request")
	_, ok = slot(withdrawBlocked)
	assert.False(t, ok)
	setOptIn(withdrawBlocked, "true")
	require.True(t, reconcile(withdrawBlocked).Changed, "opting in again sends the request again")
	message, ok = slot(withdrawBlocked)
	require.True(t, ok)
	assert.Equal(t, unnamed, message)
	_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: withdrawBlocked.ID, Actor: "worker",
		Patch: map[string]jsontext.Value{notification.MetadataKey(worker): jsontext.Value("null")},
	})
	require.NoError(t, err)
	assert.False(t, reconcile(withdrawBlocked).Changed, "a request the recipient cleared is not sent again")
	_, ok = slot(withdrawBlocked)
	assert.False(t, ok)

	// A manual request keeps the slot; once cleared, the unblock request follows.
	manualBlocked := create(project.ID, "blocked with a manual request", optIn)
	manualBlocker := create(project.ID, "manual blocker", nil)
	block(manualBlocker, manualBlocked)
	closeIssue(manualBlocker)
	manualKey := notification.MetadataKey(worker)
	_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: manualBlocked.ID, Actor: "coordinator",
		Patch: map[string]jsontext.Value{manualKey: jsontext.Value(`{"from":"coordinator","message":"Please review"}`)},
	})
	require.NoError(t, err)
	assert.False(t, reconcile(manualBlocked).Changed)
	message, ok = slot(manualBlocked)
	require.True(t, ok)
	assert.Equal(t, "Please review", message)
	_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: manualBlocked.ID, Actor: "worker",
		Patch: map[string]jsontext.Value{manualKey: jsontext.Value("null")},
	})
	require.NoError(t, err)
	require.True(t, reconcile(manualBlocked).Changed)
	message, ok = slot(manualBlocked)
	require.True(t, ok)
	assert.Equal(t, unnamed, message)

	// A blocker imported already closed has no close event in the local log;
	// the request is still sent and the sweep does not fail.
	importProject, err := store.CreateProject(ctx, "unblock-import-project")
	require.NoError(t, err)
	closedAt := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: importProject.ID, Source: "plane:example", Actor: "plane-sync",
		Items: []db.ImportItem{{
			ExternalID: "work-item:closed", Title: "Imported closed blocker", Author: "plane-unknown",
			Status: "closed", ClosedReason: new("done"), ClosedAt: &closedAt,
			CreatedAt: closedAt.Add(-time.Hour), UpdatedAt: closedAt,
		}},
	})
	require.NoError(t, err)
	mapping, err := store.ImportMappingBySource(ctx, importProject.ID, "plane:example", "issue", "work-item:closed")
	require.NoError(t, err)
	importedBlocker, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	importedBlocked := create(project.ID, "blocked by an imported issue", optIn)
	block(importedBlocker, importedBlocked)
	require.True(t, reconcile(importedBlocked).Changed)
	message, ok = slot(importedBlocked)
	require.True(t, ok)
	assert.Equal(t, unnamed, message)

	// Only explicit events date a departure. A blocker closed by a re-run
	// import (an issue.updated event carrying the status) still unblocks the
	// issue, and a request is written because no person cleared one.
	rerunItem := func(status string, updated time.Time) db.ImportItem {
		item := db.ImportItem{
			ExternalID: "work-item:rerun", Title: "Re-run blocker", Author: "plane-unknown",
			Status: status, CreatedAt: closedAt.Add(-time.Hour), UpdatedAt: updated,
		}
		if status == "closed" {
			item.ClosedReason, item.ClosedAt = new("done"), &updated
		}
		return item
	}
	rerun := func(item db.ImportItem) {
		t.Helper()
		_, _, err := store.ImportBatch(ctx, db.ImportBatchParams{
			ProjectID: importProject.ID, Source: "plane:example", Actor: "plane-sync", Items: []db.ImportItem{item},
		})
		require.NoError(t, err)
	}
	rerun(rerunItem("open", closedAt))
	rerunMapping, err := store.ImportMappingBySource(ctx, importProject.ID, "plane:example", "issue", "work-item:rerun")
	require.NoError(t, err)
	rerunBlocker, err := store.IssueByID(ctx, *rerunMapping.IssueID)
	require.NoError(t, err)
	rerunBlocked := create(project.ID, "blocked by a re-run imported issue", optIn)
	block(rerunBlocker, rerunBlocked)
	assert.False(t, reconcile(rerunBlocked).Changed, "the imported blocker is still open")
	rerun(rerunItem("closed", closedAt.Add(time.Hour)))
	require.True(t, reconcile(rerunBlocked).Changed, "a close carried by a re-run import still unblocks")
	message, ok = slot(rerunBlocked)
	require.True(t, ok)
	assert.Equal(t, unnamed, message)

	// A blocker closed through federation ingest on the hub notifies the owner.
	hubProject, err := store.CreateProject(ctx, "unblock-hub-project")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, hubProject.ID, "operator")
	require.NoError(t, err)
	spokeUID, err := uid.New()
	require.NoError(t, err)
	remoteUID, err := uid.New()
	require.NoError(t, err)
	remoteShort := strings.ToLower(remoteUID[len(remoteUID)-4:])
	_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID: hubProject.ID, SpokeInstanceUID: spokeUID, BoundActor: "member",
		Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: NewRemoteEvent(
			t, hubProject, &remoteUID, "issue.created", "member", spokeUID, 300,
			jsontext.Value(`{"uid":"`+remoteUID+`","short_id":"`+remoteShort+`","title":"remote blocker","body":"","author":"member","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`),
		)}},
	})
	require.NoError(t, err)
	remoteBlocker, err := store.IssueByUID(ctx, remoteUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	hubBlocked := create(hubProject.ID, "hub work waiting on a spoke issue", optIn)
	block(remoteBlocker, hubBlocked)
	assert.False(t, reconcile(hubBlocked).Changed)
	_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID: hubProject.ID, SpokeInstanceUID: spokeUID, BoundActor: "member",
		Events: []db.FederationIngestEvent{{SourceEventID: 2, Event: NewRemoteEvent(
			t, hubProject, &remoteUID, "issue.closed", "member", spokeUID, 301,
			jsontext.Value(`{"reason":"done","closed_at":"2026-05-23T12:02:00.000Z"}`),
		)}},
	})
	require.NoError(t, err)
	require.True(t, reconcile(hubBlocked).Changed, "the federated close unblocks the hub issue")
	message, ok = slot(hubBlocked)
	require.True(t, ok)
	assert.Equal(t, unnamed, message)

	// A request a person cleared stays cleared when a full-issue restatement
	// leaves the blocker closed: a repeated-import snapshot is not a departure.
	restatedUID, err := uid.New()
	require.NoError(t, err)
	restatedShort := strings.ToLower(restatedUID[len(restatedUID)-4:])
	grant, err := store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spokeUID, ProjectID: &hubProject.ID, Capabilities: "push,pull", Actor: "operator",
	})
	require.NoError(t, err)
	ingest := func(sourceEventID int64, eventType string, hlc int64, payload string) {
		t.Helper()
		_, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID: hubProject.ID, SpokeInstanceUID: spokeUID, BoundActor: "member",
			FederationEnrollmentID: grant.Enrollment.ID, EventFeatures: feddb.SupportedEventFeatures,
			Events: []db.FederationIngestEvent{{SourceEventID: sourceEventID, Event: NewRemoteEvent(
				t, hubProject, &restatedUID, eventType, "member", spokeUID, hlc, jsontext.Value(payload),
			)}},
		})
		require.NoError(t, err)
	}
	ingest(3, "issue.created", 310,
		`{"uid":"`+restatedUID+`","short_id":"`+restatedShort+`","title":"restated blocker","body":"","author":"member","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
	restatedBlocker, err := store.IssueByUID(ctx, restatedUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	restatedBlocked := create(hubProject.ID, "hub work waiting on a restated issue", optIn)
	block(restatedBlocker, restatedBlocked)
	ingest(4, "issue.closed", 311, `{"reason":"done","closed_at":"2026-05-23T12:02:00.000Z"}`)
	require.True(t, reconcile(restatedBlocked).Changed)
	_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: restatedBlocked.ID, Actor: "worker",
		Patch: map[string]jsontext.Value{notification.MetadataKey(worker): jsontext.Value("null")},
	})
	require.NoError(t, err)
	assert.False(t, reconcile(restatedBlocked).Changed)
	ingest(5, db.RepeatedImportEventType, 313, string(IssueDocument(t, restatedUID, jsontext.Value(
		`{"uid":"`+restatedUID+`","title":"restated blocker","author":"member","status":"closed","closed_reason":"done","closed_at":"2026-05-23T12:02:00.000Z","metadata":{}}`))))
	assert.False(t, reconcile(restatedBlocked).Changed, "a restatement that leaves the blocker closed does not bring back a cleared request")
	_, ok = slot(restatedBlocked)
	assert.False(t, ok)

	// An explicit false is not an opt-in.
	declined := create(project.ID, "declined", map[string]jsontext.Value{"notify_on_unblock": jsontext.Value(`false`)})
	declinedBlocker := create(project.ID, "declined blocker", nil)
	block(declinedBlocker, declined)
	closeIssue(declinedBlocker)
	assert.False(t, candidate(declined))
	assert.False(t, reconcile(declined).Changed)

	// Without the opt-in nothing is sent, and the issue is never a candidate.
	plain := create(project.ID, "not opted in", nil)
	plainBlocker := create(project.ID, "plain blocker", nil)
	block(plainBlocker, plain)
	closeIssue(plainBlocker)
	assert.False(t, candidate(plain))
	assert.False(t, reconcile(plain).Changed)
	_, ok = slot(plain)
	assert.False(t, ok)

	// An enabled spoke only receives the hub's metadata events.
	spokeProject, err := store.CreateProject(ctx, "unblock-spoke-project")
	require.NoError(t, err)
	spokeIssue := create(spokeProject.ID, "spoke work", optIn)
	spokeBlocker := create(spokeProject.ID, "spoke blocker", nil)
	block(spokeBlocker, spokeIssue)
	closeIssue(spokeBlocker)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: spokeProject.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 42, HubProjectUID: spokeProject.UID, Actor: "member", Enabled: true,
	})
	require.NoError(t, err)
	assert.False(t, candidate(spokeIssue))
	assert.False(t, reconcile(spokeIssue).Changed)
	_, ok = slot(spokeIssue)
	assert.False(t, ok)
	return nil
}
