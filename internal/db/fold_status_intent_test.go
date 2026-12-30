package db

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFoldStatusIntentSurvivesOnlyEffectiveExplicitTransitions(t *testing.T) {
	for _, tc := range []struct {
		name       string
		events     []FoldEvent
		state, uid string
	}{
		{"close survives closed snapshot", []FoldEvent{testEvent("issue.closed", 2, `{"reason":"done"}`), testEvent("issue.snapshot", 3, `{"uid":"issue-1","status":"closed","title":"Refreshed title"}`)}, "closed", "event-002"},
		{"reopen survives open update", []FoldEvent{testEvent("issue.reopened", 2, `{}`), testEvent("issue.updated", 3, `{"status":"open","body":"Updated body"}`)}, "open", "event-002"},
		{"opposite imported transition supersedes close", []FoldEvent{testEvent("issue.closed", 2, `{"reason":"done"}`), testEvent("issue.updated", 3, `{"status":"open"}`)}, "open", ""},
		{"later snapshot cannot resurrect superseded close", []FoldEvent{testEvent("issue.closed", 2, `{"reason":"done"}`), testEvent("issue.updated", 3, `{"status":"open"}`), testEvent("issue.snapshot", 4, `{"uid":"issue-1","status":"closed"}`)}, "closed", ""},
		{"delayed older close loses to reopen", []FoldEvent{testEvent("issue.reopened", 3, `{}`), testEvent("issue.closed", 2, `{"reason":"done"}`)}, "open", "event-003"},
		{"unrelated edit retains close", []FoldEvent{testEvent("issue.closed", 2, `{"reason":"done"}`), testEvent("issue.updated", 3, `{"title":"Edited title"}`)}, "closed", "event-002"},
		{"snapshot alone has no explicit authority", []FoldEvent{testEvent("issue.snapshot", 2, `{"uid":"issue-1","status":"closed"}`)}, "closed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := testEvent("issue.created", 1, `{"uid":"issue-1","status":"open","title":"Initial title"}`)
			got := FoldEvents(append([]FoldEvent{initial}, tc.events...)).Issues["issue-1"]
			require.Equal(t, tc.state, got.Status)
			require.Equal(t, tc.uid, got.StatusIntentUID)
		})
	}
}

func TestFoldStatusMetadataStaysOutOfSerialization(t *testing.T) {
	issue := FoldEvents([]FoldEvent{testEvent("issue.closed", 1, `{"reason":"done"}`)}).Issues["issue-1"]
	encoded, err := json.Marshal(issue)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(encoded, &fields))
	require.Equal(t, "closed", fields["Status"])
	require.NotContains(t, fields, "StatusIntentUID")
	require.NotContains(t, fields, "StatusClock")
}

func TestFoldStatusClockIncludesSameStateRestatements(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","status":"open"}`),
		testEvent("issue.closed", 2, `{"reason":"done"}`),
		testEvent("issue.snapshot", 3, `{"uid":"issue-1","status":"closed"}`),
		testEvent("issue.updated", 4, `{"title":"Unrelated edit"}`),
	}
	got := FoldEvents(events).Issues["issue-1"]
	require.Equal(t, "event-003", got.StatusClock.EventUID)
	require.Equal(t, "event-002", got.StatusIntentUID)
}
