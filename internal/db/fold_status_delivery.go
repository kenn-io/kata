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
