package db

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/notification"
)

// Unblocked describes an opted-in issue that has lost its last open blocker.
// The zero value means the issue is not unblocked.
type Unblocked struct {
	// Ready is set when the issue has blockers and none still blocks.
	Ready bool
	// AfterEventID is the last blocker's departure: the smallest of the latest
	// issue.closed, issue.soft_deleted and project.removed event ids among the
	// states it is in, or 0 when the local log holds none. There is no check
	// for a later reopen, so a blocker closed by connector sync, re-run import
	// or snapshot restatement keeps whatever id it had (0, or an earlier close
	// before a reopen). A person's clear by a later local event suppresses a
	// new request.
	AfterEventID int64
	// Blockers is the request's blockers list, sorted: the UIDs of the
	// blockers in the issue's own project, and notification.OtherProjectBlocker
	// once for any blocker in another project. Reads hide the request from a
	// caller who may not read one of them.
	Blockers []string
}

// BlockerState is one blocker of an issue as a store reads it. Each event id
// is the latest local issue.closed, issue.soft_deleted or project.removed
// event for the blocker, with no check for a later reopen, and is only
// meaningful when the matching flag is set; 0 means the log holds no event.
type BlockerState struct {
	UID string
	// OtherProject is set for a blocker outside the blocked issue's project.
	OtherProject bool
	Closed       bool
	Deleted      bool
	Archived     bool
	ClosedEvent  int64
	DeletedEvent int64
	ArchiveEvent int64
}

// LastDeparture returns the zero Unblocked when blockers is empty or any
// blocker still blocks. Otherwise it returns Ready with the newest departure
// event id among the blockers. A blocker's departure is the smallest event id
// among the states its flags say it is in.
func LastDeparture(blockers []BlockerState) Unblocked {
	var last Unblocked
	for _, blocker := range blockers {
		if !blocker.Closed && !blocker.Deleted && !blocker.Archived {
			return Unblocked{}
		}
		departed := int64(-1)
		for _, held := range []struct {
			on bool
			id int64
		}{{blocker.Closed, blocker.ClosedEvent}, {blocker.Deleted, blocker.DeletedEvent}, {blocker.Archived, blocker.ArchiveEvent}} {
			if held.on && (departed < 0 || held.id < departed) {
				departed = held.id
			}
		}
		if !last.Ready || departed > last.AfterEventID {
			last.Ready, last.AfterEventID = true, departed
		}
		if blocker.OtherProject {
			last.Blockers = append(last.Blockers, notification.OtherProjectBlocker)
		} else {
			last.Blockers = append(last.Blockers, blocker.UID)
		}
	}
	slices.Sort(last.Blockers)
	last.Blockers = slices.Compact(last.Blockers)
	return last
}

type dueNotificationSource struct {
	kind    notification.Kind
	value   string
	present bool
	due     bool
}

// NotifyOnUnblock reports whether the issue metadata opts in to an inbox
// request when its last open blocker closes.
func NotifyOnUnblock(current jsontext.Value) bool {
	var values struct {
		Enabled bool `json:"notify_on_unblock"`
	}
	return len(current) > 0 && json.Unmarshal(current, &values) == nil && values.Enabled
}

// PlanDueNotification returns an ordinary issue metadata patch. An empty map
// means the issue's current inbox state already matches its planning dates.
// unblocked is the zero value when the issue is not opted in or still has an
// open blocker. While the issue is unblocked and the slot is empty, an unblock
// request is written unless a non-system actor cleared one after its last
// blocker departed. A request the system withdrew does not count.
// History must be in merge order, oldest first.
// Only scheduled dates use scheduledDefaultTimezone's recurrence fallback.
func PlanDueNotification(
	current jsontext.Value,
	owner string,
	author string,
	now time.Time,
	defaultTimezone string,
	scheduledDefaultTimezone string,
	history []Event,
	unblocked Unblocked,
) (map[string]jsontext.Value, error) {
	recipient := owner
	if recipient == "" {
		recipient = author
	}
	recipient, err := notification.NormalizeRecipient(recipient)
	if err != nil {
		return nil, fmt.Errorf("notification recipient: %w", err)
	}

	values := make(map[string]jsontext.Value)
	if len(current) > 0 && string(current) != "null" {
		if err := json.Unmarshal(current, &values); err != nil {
			return nil, fmt.Errorf("decode issue metadata: %w", err)
		}
	}
	sources := make([]dueNotificationSource, 0, 3)
	for _, kind := range []notification.Kind{notification.Scheduled, notification.Deadline} {
		timezone := defaultTimezone
		if kind == notification.Scheduled {
			timezone = scheduledDefaultTimezone
		}
		value, present, due, err := metadata.ScheduleFieldDue(
			string(current), string(kind), now, timezone,
		)
		if err != nil {
			return nil, fmt.Errorf("evaluate %s: %w", kind, err)
		}
		// The web user sees a date they set in Today, so it asks nothing.
		if kind == notification.Scheduled && due {
			if setBy, _ := scheduledValueSet(history, value); setBy == notification.WebActor {
				due = false
			}
		}
		sources = append(sources, dueNotificationSource{kind: kind, value: value, present: present, due: due})
	}

	sources = append(sources, dueNotificationSource{
		kind:    notification.Unblocked,
		value:   strings.Join(unblocked.Blockers, ","),
		present: unblocked.Ready, due: unblocked.Ready,
	})

	patch := make(map[string]jsontext.Value)
	targetKey := notification.MetadataKey(recipient)
	for key, raw := range values {
		automatic, ok := notification.ParseAutomatic(key, raw)
		if !ok {
			continue
		}
		keep := automatic.Recipient == recipient
		if keep {
			keep = false
			for _, source := range sources {
				if source.kind == automatic.Kind && source.present && source.due &&
					source.value == automatic.SourceValue {
					keep = true
					break
				}
			}
		}
		if !keep {
			patch[key] = jsontext.Value("null")
		}
	}
	// An unread unblock request whose blocker list changed while the issue
	// stayed unblocked (a link added to a closed issue, or removed) is the same
	// request: it is rewritten in place, whatever cleared an earlier one.
	if automatic, ok := notification.ParseAutomatic(targetKey, values[targetKey]); ok &&
		automatic.Kind == notification.Unblocked && unblocked.Ready && string(patch[targetKey]) == "null" {
		desired, err := notification.MarshalSystem(notification.Unblocked, strings.Join(unblocked.Blockers, ","))
		if err != nil {
			return nil, err
		}
		patch[targetKey] = desired
		return patch, nil
	}

	if raw, occupied := values[targetKey]; occupied && string(raw) != "null" {
		if clearing, ok := patch[targetKey]; !ok || string(clearing) != "null" {
			return patch, nil
		}
	}
	for _, source := range sources {
		if !source.present || !source.due {
			continue
		}
		desired, err := notification.MarshalSystem(source.kind, source.value)
		if err != nil {
			return nil, err
		}
		if source.kind == notification.Unblocked {
			if unblockClearedByPerson(history, targetKey, unblocked.AfterEventID) {
				continue
			}
		} else if dueNotificationDelivered(history, targetKey, desired) {
			continue
		}
		patch[targetKey] = desired
		break
	}
	return patch, nil
}

// A person's clear survives a later system withdrawal in merged history.
// Otherwise the system can withdraw or replace an unread request. A reply notice
// written into the slot leaves it unread, even when a synced copy that hadn't
// received the reminder records an empty old value, unless a whole copy had
// already removed the reminder. Any other non-system change of the reminder
// acknowledges it.
func dueNotificationDelivered(history []Event, key string, desired jsontext.Value) bool {
	delivered, removed := false, false
	for _, event := range history {
		var payload map[string]jsontext.Value
		if json.Unmarshal([]byte(event.Payload), &payload) != nil {
			continue
		}
		switch event.Type {
		case "issue.created", "issue.snapshot", RepeatedImportEventType:
			var values map[string]jsontext.Value
			if json.Unmarshal(payload["metadata"], &values) == nil && !notification.IsReplyNotice(values[key]) {
				removed = !equalNotificationValue(values[key], desired)
				delivered = delivered || !removed
			}
		case "issue.metadata_updated":
			var diff map[string]struct {
				From jsontext.Value `json:"from"`
				To   jsontext.Value `json:"to"`
			}
			if json.Unmarshal(payload["diff"], &diff) != nil {
				continue
			}
			change := diff[key] // An absent key matches no branch below.
			if equalNotificationValue(change.To, desired) {
				delivered, removed = true, false
			} else if notification.IsReplyNotice(change.To) {
				delivered = delivered && removed
			} else if equalNotificationValue(change.From, desired) {
				if event.Actor != SystemActor {
					return true
				}
				delivered = false
			}
		}
	}
	return delivered
}

func equalNotificationValue(left, right jsontext.Value) bool {
	if len(left) == 0 || string(left) == "null" {
		return false
	}
	return bytes.Equal(metadata.NormalizeJSON(left), metadata.NormalizeJSON(right))
}

// unblockClearedByPerson reports whether the latest clear of an automatic
// unblock request from key, among events with a local id above after, was by
// a non-system actor (a person or agent, not necessarily the recipient: spokes
// rewrite actors). Clears by the system (a new blocker, a removed link, an
// opt-out) withdraw a request and do not count, so the request is written again
// once the issue is unblocked; a later system withdrawal also outranks an
// earlier person's clear. Local ids follow the order this daemon applied
// events, so a close that arrived through federation still precedes a clear
// written after it.
func unblockClearedByPerson(history []Event, key string, after int64) bool {
	latest, byPerson := after, false
	for _, event := range history {
		if event.ID <= latest || event.Type != "issue.metadata_updated" {
			continue
		}
		var payload struct {
			Diff map[string]struct {
				From jsontext.Value `json:"from"`
				To   jsontext.Value `json:"to"`
			} `json:"diff"`
		}
		if json.Unmarshal([]byte(event.Payload), &payload) != nil {
			continue
		}
		change, ok := payload.Diff[key]
		if !ok || (len(change.To) > 0 && string(change.To) != "null") {
			continue
		}
		if automatic, ok := notification.ParseAutomatic(key, change.From); ok && automatic.Kind == notification.Unblocked {
			latest, byPerson = event.ID, event.Actor != SystemActor
		}
	}
	return byPerson
}
