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
