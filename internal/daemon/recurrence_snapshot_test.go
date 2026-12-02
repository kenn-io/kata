package daemon

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestSnapshotResolvesInheritedRecurrenceTimezone(t *testing.T) {
	fallback := "Asia/Tokyo"
	data := db.UISnapshotData{Recurrences: []db.Recurrence{{Timezone: "America/New_York", FallbackTimezone: &fallback}}}
	response, err := snapshotResponse(t.Context(), data, normalizedUISnapshotIntent{SelectedIssueUID: "issue", DefaultTimezone: "Europe/Paris"}, uiPolicy{}, "validator")
	require.NoError(t, err)
	require.Equal(t, "Europe/Paris", response.Body.Selected.Recurrences[0].Timezone)
	require.Equal(t, "America/New_York", data.Recurrences[0].Timezone)
}
