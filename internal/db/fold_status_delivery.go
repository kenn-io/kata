package db

import (
	"slices"
	"sort"
)

// FoldStatusEventTypes returns the issue events whose order decides an
// issue's status and the explicit close or reopen it rests on. The snapshot
// inside an issue.moved event only seeds a baseline before them.
func FoldStatusEventTypes() []string {
	return []string{"issue.created", "issue.snapshot", "issue.updated", RepeatedImportEventType, "issue.closed", "issue.reopened"}
}

// StatusHistoryPredicate matches the events aliased e that FoldEvents needs to
// find an issue's status and the close it rests on. A move is one: its snapshot
// can hold the closing time that picks an imported close. An issue.updated
// event is one only when it sets the status or closing time. hasKey tests
// whether an event's payload has a key.
//
// Both engines use idx_events_issue_status only while the query repeats its
// condition, so change this together with that index.
func StatusHistoryPredicate(hasKey func(key string) string) string {
	return `(e.type IN ('issue.created','issue.snapshot','` + RepeatedImportEventType + `','issue.closed','issue.reopened','issue.moved')` +
		` OR (e.type = 'issue.updated' AND (` + hasKey("status") + ` OR ` + hasKey("closed_at") + `)))`
}

// ReconcileFoldStatusIntent advances private write intent from the previously
// effective status writer. Late historical events cannot replace or cancel an
// already pending mutation. Newly effective events use the ordinary fold rules
// so same-state restatements retain intent and opposite transitions clear it.
func ReconcileFoldStatusIntent(previous, current FoldIssue, pendingUID string, accepted []FoldEvent) string {
	if current.UID == "" {
		return ""
	}
	previous.UID = current.UID
	previous.StatusIntentUID = pendingUID
	if previous.Status == "" {
		previous.Status = "open"
	}
	projection := FoldEvents(nil)
	projection.Issues[current.UID] = previous
	ordered := append([]FoldEvent(nil), accepted...)
	sort.SliceStable(ordered, func(i, j int) bool { return CompareClock(ClockOf(ordered[i]), ClockOf(ordered[j])) < 0 })
	for _, event := range ordered {
		if CompareClock(ClockOf(event), previous.StatusClock) <= 0 || event.IssueUID != current.UID {
			continue
		}
		if slices.Contains(FoldStatusEventTypes(), event.Type) {
			projection.Apply(event)
		}
	}
	effective := projection.Issues[current.UID]
	if effective.Status != current.Status {
		return ""
	}
	if effective.StatusIntentUID == pendingUID || effective.StatusIntentUID == current.StatusIntentUID {
		return effective.StatusIntentUID
	}
	return ""
}
