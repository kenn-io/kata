package db

import (
	"slices"
	"sort"
	"strings"
)

// FoldStatusWriterEventTypes are the event types whose payload or type sets an
// issue's status in the fold. Created, snapshot, updated and restated events
// carry the status (and deleted_at) in the payload; closed and reopened set it
// by type.
var FoldStatusWriterEventTypes = []string{"issue.created", "issue.snapshot", "issue.updated", RepeatedImportEventType, "issue.closed", "issue.reopened"}

// FoldStatusWriterSQLList renders FoldStatusWriterEventTypes as a SQL IN list
// body such as 'issue.created', 'issue.snapshot'.
func FoldStatusWriterSQLList() string {
	quoted := make([]string, len(FoldStatusWriterEventTypes))
	for i, t := range FoldStatusWriterEventTypes {
		quoted[i] = "'" + t + "'"
	}
	return strings.Join(quoted, ", ")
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
	sort.SliceStable(ordered, func(i, j int) bool { return compareClock(clockOf(ordered[i]), clockOf(ordered[j])) < 0 })
	for _, event := range ordered {
		if compareClock(clockOf(event), previous.StatusClock) <= 0 || event.IssueUID != current.UID {
			continue
		}
		if slices.Contains(FoldStatusWriterEventTypes, event.Type) {
			projection.apply(event)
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
