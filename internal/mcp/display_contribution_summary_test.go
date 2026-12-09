package mcpserver

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestCommentSummariesCarryRetainedContributor(t *testing.T) {
	writer, blank := "writer", ""
	for _, tc := range []struct {
		name     string
		retained *string
		want     string
	}{
		{name: "retained", retained: &writer, want: `"attributed_teammate":"writer"`},
		{name: "deliberately blank", retained: &blank, want: `"attributed_teammate":""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, summary := range []any{
				commentSummary(generated.Comment{UID: "c", AttributedTeammate: tc.retained}),
				commentReadSummary(generated.CommentOut{UID: "c", AttributedTeammate: tc.retained}),
				commentLinkSummary(generated.CommentLink{AttributedTeammate: tc.retained}),
			} {
				encoded, err := json.Marshal(summary)
				require.NoError(t, err)
				require.Contains(t, string(encoded), tc.want)
			}
		})
	}
	encoded, err := json.Marshal(commentSummary(generated.Comment{UID: "c"}))
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "attributed_teammate", "older daemons omit the field")
}

func TestEventSummaryCarriesRetainedContributor(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload string
		want    *string
	}{
		{name: "retained", payload: `{"attributed_teammate":"writer"}`, want: new("writer")},
		{name: "deliberately blank", payload: `{"attributed_teammate":""}`, want: new("")},
		{name: "invalid handle is suppressed", payload: `{"attributed_teammate":"not a handle"}`, want: new("")},
		{name: "absent", payload: `{"body":"x"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			summary := eventSummary(&generated.Event{UID: "e", Type: "issue.commented", Payload: tc.payload})
			require.Equal(t, tc.want, summary.AttributedTeammate)
		})
	}
}
