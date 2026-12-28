package crondb

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

func TestPlanDueNotificationRoutesAndOrdersExistingInboxValues(t *testing.T) {
	now := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		metadata  string
		owner     string
		author    string
		wantKey   string
		wantValue string
	}{
		{
			name: "owner receives scheduled date before deadline",
			metadata: `{"scheduled_on":"2026-09-16T09:00",` +
				`"deadline_on":"2026-09-15"}`,
			owner:     "worker-a",
			author:    "coordinator",
			wantKey:   notification.MetadataKey("worker-a"),
			wantValue: `{"from":"system","message":"Scheduled date reached: 2026-09-16T09:00"}`,
		},
		{
			name:      "author receives unowned deadline",
			metadata:  `{"deadline_on":"2026-09-15"}`,
			author:    "coordinator",
			wantKey:   notification.MetadataKey("coordinator"),
			wantValue: `{"from":"system","message":"Deadline reached: 2026-09-15"}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			patch, err := PlanDueNotification(json.RawMessage(test.metadata), test.owner, test.author, now, "UTC", "UTC", nil, Unblocked{})
			require.NoError(t, err)
			require.Len(t, patch, 1)
			assert.JSONEq(t, test.wantValue, string(patch[test.wantKey]))
		})
	}
}

func TestPlanDueNotificationPreservesManualSlotAndCleansOnlyStaleAutomaticValues(t *testing.T) {
	now := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	key := notification.MetadataKey("worker-a")
	manual := `{"from":"coordinator","message":"Please review"}`
	patch, err := PlanDueNotification(
		json.RawMessage(`{"scheduled_on":"2026-09-16","`+key+`":`+manual+`}`),
		"worker-a", "coordinator", now, "UTC", "UTC", nil, Unblocked{},
	)
	require.NoError(t, err)
	assert.Empty(t, patch)

	oldKey := notification.MetadataKey("worker-old")
	patch, err = PlanDueNotification(
		json.RawMessage(`{"scheduled_on":"2026-09-16","`+oldKey+`":`+
			`{"from":"system","message":"Scheduled date reached: 2026-09-16"}}`),
		"worker-a", "coordinator", now, "UTC", "UTC", nil, Unblocked{},
	)
	require.NoError(t, err)
	assert.Equal(t, json.RawMessage("null"), patch[oldKey])
	assert.JSONEq(t,
		`{"from":"system","message":"Scheduled date reached: 2026-09-16"}`,
		string(patch[key]),
	)
}

func TestPlanDueNotificationSkipsTheWebUsersScheduledDate(t *testing.T) {
	now := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	webKey := notification.MetadataKey(notification.WebActor)
	agentKey := notification.MetadataKey("worker-a")
	sent := jsontext.Value(`{"from":"system","message":"Scheduled date reached: 2026-09-16"}`)
	deadline := jsontext.Value(`{"from":"system","message":"Deadline reached: 2026-09-16"}`)
	const scheduled = `{"scheduled_on":"2026-09-16"}`
	event := func(eventType, actor, payload string) db.Event {
		return db.Event{Type: eventType, Actor: actor, Payload: payload}
	}
	created := func(actor string) db.Event {
		return event("issue.created", actor, `{"metadata":`+scheduled+`}`)
	}
	edited := func(actor string) db.Event {
		return event("issue.metadata_updated", actor,
			`{"diff":{"scheduled_on":{"from":null,"to":"2026-09-16"}}}`)
	}
	web := notification.WebActor
	for _, tt := range []struct {
		name, metadata, owner, author string
		history                       []db.Event
		want                          map[string]jsontext.Value
	}{
		{name: "web task", metadata: scheduled, author: web, history: []db.Event{created(web)}},
		{name: "agent task", metadata: scheduled, author: "worker-a", history: []db.Event{edited(web)}},
		{name: "claimed by an agent", metadata: scheduled, owner: "worker-a", author: web,
			history: []db.Event{created(web), event("issue.snapshot", "operator", `{"metadata":`+scheduled+`}`)}},
		{name: "next occurrence", metadata: scheduled, author: web,
			history: []db.Event{event("recurrence.materialized", web, `{"occurrence_key":"2026-09-16"}`)}},
		{name: "agent follow-up on a web task", metadata: scheduled, author: web,
			history: []db.Event{created("worker-a"), edited(web), edited("worker-a")},
			want:    map[string]jsontext.Value{webKey: sent}},
		{name: "signed-in account", metadata: scheduled, author: "worker-a",
			history: []db.Event{created("worker-a")},
			want:    map[string]jsontext.Value{agentKey: sent}},
		{name: "date restated by an import", metadata: scheduled, author: "worker-a",
			history: []db.Event{
				event("issue.created", web, `{"metadata":{}}`),
				event(db.RepeatedImportEventType, web, `{"metadata":`+scheduled+`}`),
			},
			want: map[string]jsontext.Value{agentKey: sent}},
		{name: "sent request is withdrawn", author: web,
			metadata: `{"scheduled_on":"2026-09-16","` + webKey + `":` + string(sent) + `}`,
			history:  []db.Event{created(web)},
			want:     map[string]jsontext.Value{webKey: jsontext.Value("null")}},
		{name: "deadline still asks", author: web,
			metadata: `{"scheduled_on":"2026-09-16","deadline_on":"2026-09-16"}`,
			history:  []db.Event{created(web)},
			want:     map[string]jsontext.Value{webKey: deadline}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			patch, err := PlanDueNotification(json.RawMessage(tt.metadata), tt.owner, tt.author,
				now, "UTC", "UTC", tt.history, Unblocked{})
			require.NoError(t, err)
			want := tt.want
			if want == nil {
				want = map[string]jsontext.Value{}
			}
			assert.Equal(t, want, patch)
		})
	}
}

// A reply notice leaves the reminder it took the slot from unread. A person's or
// agent's request written over the reminder acknowledges it.
func TestPlanDueNotificationAfterAReplacedReminder(t *testing.T) {
	now := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	key := notification.MetadataKey("worker-a")
	value := `{"from":"system","message":"Scheduled date reached: 2026-09-16"}`
	reply := `{"from":"bob","message":"latest: reply","re":"original","kind":"reply"}`
	request := `{"from":"bob","message":"Please check this"}`
	for name, test := range map[string]struct {
		from, to string
		returns  bool
	}{
		"reply over the reminder":              {from: value, to: reply, returns: true},
		"reply from a copy without the notice": {from: "null", to: reply, returns: true},
		"request over the reminder":            {from: value, to: request},
	} {
		t.Run(name, func(t *testing.T) {
			history := []db.Event{
				notificationChange(key, 1, 10, db.SystemActor, "null", value),
				notificationChange(key, 2, 20, "bob", test.from, test.to),
				notificationChange(key, 3, 30, "worker-a", test.to, "null"),
			}
			patch, err := PlanDueNotification(
				json.RawMessage(`{"scheduled_on":"2026-09-16"}`),
				"worker-a", "coordinator", now, "UTC", "UTC", history, Unblocked{},
			)
			require.NoError(t, err)
			if test.returns {
				assert.JSONEq(t, value, string(patch[key]))
			} else {
				assert.Empty(t, patch)
			}
		})
	}
}

// A newer imported copy in which a reply took the reminder's slot leaves the
// reminder unread.
func TestPlanDueNotificationAfterAnImportedReply(t *testing.T) {
	now := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	key := notification.MetadataKey("worker-a")
	value := `{"from":"system","message":"Scheduled date reached: 2026-09-16"}`
	reply, err := notification.LinkValue(notification.Identity{Actor: "bob"}, "original", "reply")
	require.NoError(t, err)
	deltas, err := db.RepeatedSnapshotDeltas("bob", jsontext.Value(`{}`), jsontext.Value(
		`{"metadata":{"scheduled_on":"2026-09-16","`+key+`":`+string(reply)+`}}`), nil)
	require.NoError(t, err)
	require.Len(t, deltas, 1)
	history := []db.Event{
		notificationChange(key, 1, 10, db.SystemActor, "null", value),
		{Type: deltas[0].Type, Payload: string(deltas[0].Payload)},
		notificationChange(key, 3, 30, "worker-a", string(reply), "null"),
	}
	patch, err := PlanDueNotification(
		json.RawMessage(`{"scheduled_on":"2026-09-16"}`),
		"worker-a", "coordinator", now, "UTC", "UTC", history, Unblocked{},
	)
	require.NoError(t, err)
	assert.JSONEq(t, value, string(patch[key]))
}

func TestPlanDueNotificationTreatsWrittenAndClearedValuesAsDelivered(t *testing.T) {
	now := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	key := notification.MetadataKey("worker-a")
	value := `{"from":"system","message":"Scheduled date reached: 2026-09-16"}`
	history := []db.Event{
		{Type: "issue.metadata_updated", Payload: `{"diff":{"` + key + `":{"from":` + value + `,"to":null}},"revision_new":3}`},
	}
	patch, err := PlanDueNotification(
		json.RawMessage(`{"scheduled_on":"2026-09-16"}`),
		"worker-a", "coordinator", now, "UTC", "UTC", history, Unblocked{},
	)
	require.NoError(t, err)
	assert.Empty(t, patch)

	history = []db.Event{
		{Type: "issue.snapshot", Payload: `{"metadata":{"scheduled_on":"2026-09-16","` + key + `":` + value + `}}`},
	}
	patch, err = PlanDueNotification(
		json.RawMessage(`{"scheduled_on":"2026-09-16"}`),
		"worker-a", "coordinator", now, "UTC", "UTC", history, Unblocked{},
	)
	require.NoError(t, err)
	assert.Empty(t, patch)

	// A whole copy carries the issue's metadata like a snapshot, so a
	// reminder it held counts as delivered even after a later copy drops it.
	history = []db.Event{
		{Type: db.RepeatedImportEventType, Payload: `{"status":"open","metadata":{"scheduled_on":"2026-09-16","` + key + `":` + value + `}}`},
		{Type: db.RepeatedImportEventType, Payload: `{"status":"open","metadata":{"scheduled_on":"2026-09-16"}}`},
	}
	patch, err = PlanDueNotification(
		json.RawMessage(`{"scheduled_on":"2026-09-16"}`),
		"worker-a", "coordinator", now, "UTC", "UTC", history, Unblocked{},
	)
	require.NoError(t, err)
	assert.Empty(t, patch)
}

func notificationChange(key string, id, clock int64, actor, from, to string) db.Event {
	return db.Event{
		ID: id, HLCPhysicalMS: clock, Actor: actor, Type: "issue.metadata_updated",
		Payload: `{"diff":{"` + key + `":{"from":` + from + `,"to":` + to + `}}}`,
	}
}

func TestPlanDueNotificationReturnsWithdrawnRequest(t *testing.T) {
	now := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	key := notification.MetadataKey("worker-a")
	scheduled := `{"from":"system","message":"Scheduled date reached: 2026-09-16"}`
	deadline := `{"from":"system","message":"Deadline reached: 2026-09-15"}`
	change := func(id, clock int64, actor, from, to string) db.Event {
		return notificationChange(key, id, clock, actor, from, to)
	}
	// The original delivery arrived late, so its local ID exceeds the replacement's.
	history := []db.Event{
		change(2, 10, db.SystemActor, "null", scheduled),
		change(1, 20, db.SystemActor, scheduled, deadline),
		change(3, 30, "worker-a", deadline, "null"),
	}
	current := json.RawMessage(`{"scheduled_on":"2026-09-16","deadline_on":"2026-09-15"}`)
	patch, err := PlanDueNotification(current, "worker-a", "coordinator", now, "UTC", "UTC", history, Unblocked{})
	require.NoError(t, err)
	require.JSONEq(t, scheduled, string(patch[key]))

	history = append(history,
		change(4, 40, db.SystemActor, "null", scheduled),
		// The offline clear arrived after the withdrawal but sorts before it.
		change(6, 50, "worker-a", scheduled, "null"),
		change(5, 60, db.SystemActor, scheduled, "null"),
	)
	patch, err = PlanDueNotification(current, "worker-a", "coordinator", now, "UTC", "UTC", history, Unblocked{})
	require.NoError(t, err)
	assert.Empty(t, patch)
}

func TestPlanDueNotificationRearmsChangedValueAndRejectsInvalidRecipient(t *testing.T) {
	now := time.Date(2026, 9, 17, 10, 0, 0, 0, time.UTC)
	key := notification.MetadataKey("worker-a")
	old := `{"from":"system","message":"Scheduled date reached: 2026-09-16"}`
	history := []db.Event{{Type: "issue.metadata_updated", Payload: `{"diff":{"` + key + `":{"from":null,"to":` + old + `}}}`}}

	patch, err := PlanDueNotification(
		json.RawMessage(`{"scheduled_on":"2026-09-17"}`),
		"worker-a", "coordinator", now, "UTC", "UTC", history, Unblocked{},
	)
	require.NoError(t, err)
	assert.JSONEq(t,
		`{"from":"system","message":"Scheduled date reached: 2026-09-17"}`,
		string(patch[key]),
	)

	_, err = PlanDueNotification(json.RawMessage(`{"scheduled_on":"2026-09-17"}`), "bad\nowner", "coordinator", now, "UTC", "UTC", nil, Unblocked{})
	require.Error(t, err)
}

func TestPlanDueNotificationUnblocked(t *testing.T) {
	now := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	const departureEvent = 10
	const blocker, other = "01ARZ3NDEKTSV4RRFFQ69G5FA1", "01ARZ3NDEKTSV4RRFFQ69G5FA2"
	key := notification.MetadataKey("worker-a")
	sent := `{"from":"system","message":"No open blockers remain.","blockers":["` + blocker + `"]}`
	// setEvent records a metadata write to the slot by the local event with the
	// given id; from and to are raw JSON.
	setEvent := func(id int64, from, to string) db.Event {
		return notificationChange(key, id, 0, "worker-a", from, to)
	}
	plan := func(metadata, owner string, ready bool, history []db.Event) map[string]json.RawMessage {
		t.Helper()
		var unblocked Unblocked
		if ready {
			unblocked = Unblocked{Ready: true, AfterEventID: departureEvent, Blockers: []string{blocker}}
		}
		patch, err := PlanDueNotification(json.RawMessage(metadata), owner, "coordinator", now, "UTC", "UTC", history, unblocked)
		require.NoError(t, err)
		out := make(map[string]json.RawMessage, len(patch))
		for k, v := range patch {
			out[k] = json.RawMessage(v)
		}
		return out
	}

	t.Run("sends to the owner", func(t *testing.T) {
		patch := plan(`{"notify_on_unblock":true}`, "worker-a", true, nil)
		require.Len(t, patch, 1)
		assert.JSONEq(t, sent, string(patch[key]))
	})
	t.Run("unowned issue notifies its author", func(t *testing.T) {
		patch := plan(`{"notify_on_unblock":true}`, "", true, nil)
		assert.JSONEq(t, sent, string(patch[notification.MetadataKey("coordinator")]))
	})
	t.Run("keeps an unread request", func(t *testing.T) {
		assert.Empty(t, plan(`{"notify_on_unblock":true,"`+key+`":`+sent+`}`, "worker-a", true, nil))
	})
	t.Run("clears an unread request once a blocker is open again", func(t *testing.T) {
		patch := plan(`{"notify_on_unblock":true,"`+key+`":`+sent+`}`, "worker-a", false, nil)
		assert.Equal(t, json.RawMessage("null"), patch[key])
	})
	t.Run("rewrites an unread request when the blocker list changes", func(t *testing.T) {
		stale := `{"from":"system","message":"No open blockers remain.","blockers":["` + other + `"]}`
		patch := plan(`{"notify_on_unblock":true,"`+key+`":`+stale+`}`, "worker-a", true, nil)
		assert.JSONEq(t, sent, string(patch[key]))
		// A person cleared an earlier request after the departure that now
		// counts; the unread request is still the same one, and a reached
		// schedule waits behind it as before.
		history := []db.Event{setEvent(11, "null", stale), setEvent(12, stale, "null"), setEvent(13, "null", stale)}
		patch = plan(`{"notify_on_unblock":true,"scheduled_on":"2026-09-01","`+key+`":`+stale+`}`, "worker-a", true, history)
		assert.JSONEq(t, sent, string(patch[key]))
	})
	t.Run("clears a request when no blocker link remains", func(t *testing.T) {
		patch := plan(`{"`+key+`":`+sent+`}`, "worker-a", false, nil)
		assert.Equal(t, json.RawMessage("null"), patch[key])
	})
	t.Run("a request the system withdrew does not count", func(t *testing.T) {
		withdrawn := setEvent(12, sent, "null")
		withdrawn.Actor = "system"
		history := []db.Event{setEvent(11, "null", sent), withdrawn}
		patch := plan(`{"notify_on_unblock":true}`, "worker-a", true, history)
		assert.JSONEq(t, sent, string(patch[key]))
	})
	t.Run("a clear by a person after the departure suppresses", func(t *testing.T) {
		history := []db.Event{setEvent(11, "null", sent), setEvent(12, sent, "null")}
		assert.Empty(t, plan(`{"notify_on_unblock":true}`, "worker-a", true, history))
	})
	t.Run("a later system withdrawal outranks an earlier clear by a person", func(t *testing.T) {
		withdrawn := setEvent(14, sent, "null")
		withdrawn.Actor = "system"
		history := []db.Event{setEvent(11, "null", sent), setEvent(12, sent, "null"), setEvent(13, "null", sent), withdrawn}
		patch := plan(`{"notify_on_unblock":true}`, "worker-a", true, history)
		assert.JSONEq(t, sent, string(patch[key]))
	})
	t.Run("a clear by a person before the departure does not suppress", func(t *testing.T) {
		history := []db.Event{setEvent(departureEvent-2, "null", sent), setEvent(departureEvent-1, sent, "null")}
		patch := plan(`{"notify_on_unblock":true}`, "worker-a", true, history)
		assert.JSONEq(t, sent, string(patch[key]))
	})
	t.Run("clearing a manual request is not a cleared unblock request", func(t *testing.T) {
		manual := `{"from":"coordinator","message":"Please review"}`
		history := []db.Event{setEvent(11, manual, "null")}
		patch := plan(`{"notify_on_unblock":true}`, "worker-a", true, history)
		assert.JSONEq(t, sent, string(patch[key]))
	})
	t.Run("manual request wins until cleared", func(t *testing.T) {
		manual := `{"from":"coordinator","message":"Please review"}`
		assert.Empty(t, plan(`{"notify_on_unblock":true,"`+key+`":`+manual+`}`, "worker-a", true, nil))
	})
}

func TestNotifyOnUnblock(t *testing.T) {
	assert.True(t, NotifyOnUnblock(json.RawMessage(`{"notify_on_unblock":true}`)))
	assert.False(t, NotifyOnUnblock(json.RawMessage(`{"notify_on_unblock":false}`)))
	assert.False(t, NotifyOnUnblock(json.RawMessage(`{}`)))
	assert.False(t, NotifyOnUnblock(nil))
}

func TestLastDeparture(t *testing.T) {
	closed := func(event int64) BlockerState {
		return BlockerState{UID: fmt.Sprintf("01ARZ3NDEKTSV4RRFFQ69G5F%02d", event), Closed: true, ClosedEvent: event}
	}
	uids := func(events ...int64) []string {
		var out []string
		for _, event := range events {
			out = append(out, closed(event).UID)
		}
		return out
	}
	assert.Equal(t, Unblocked{}, LastDeparture(nil))
	assert.Equal(t, Unblocked{}, LastDeparture([]BlockerState{closed(3), {}}), "an open blocker still blocks")
	assert.Equal(t, Unblocked{Ready: true, AfterEventID: 7, Blockers: uids(3, 7)}, LastDeparture([]BlockerState{closed(3), closed(7)}))
	assert.Equal(t, Unblocked{Ready: true, AfterEventID: 9, Blockers: uids(7, 9)}, LastDeparture([]BlockerState{closed(9), closed(7)}),
		"blockers are listed in UID order")
	// An archived project stops blocking at its own event, before a later close.
	archived := BlockerState{UID: closed(20).UID, Closed: true, ClosedEvent: 20, Archived: true, ArchiveEvent: 5}
	assert.Equal(t, Unblocked{Ready: true, AfterEventID: 5, Blockers: uids(20)}, LastDeparture([]BlockerState{archived}))
	// A blocker without a local event departs at 0.
	assert.Equal(t, Unblocked{Ready: true, AfterEventID: 0, Blockers: uids(0)}, LastDeparture([]BlockerState{{UID: closed(0).UID, Closed: true}}))
	// Blockers in other projects are marked once, without their UIDs.
	other := func(event int64) BlockerState {
		b := closed(event)
		b.OtherProject = true
		return b
	}
	assert.Equal(t, Unblocked{Ready: true, AfterEventID: 9, Blockers: append([]string{notification.OtherProjectBlocker}, uids(3)...)},
		LastDeparture([]BlockerState{other(9), closed(3), other(5)}))
}
