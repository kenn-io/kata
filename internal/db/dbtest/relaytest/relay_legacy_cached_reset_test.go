package relaytest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestPayloadDisclosesIssueShortID(t *testing.T) {
	t.Parallel()

	excluded := db.Issue{
		UID:     "0000000000000000000000MBER",
		ShortID: "mber",
	}
	otherUID := "00000000000000000000000001"

	cases := []struct {
		name      string
		eventType string
		payload   string
		issue     db.Issue
		wantField string
		wantHit   bool
	}{
		{
			name:      "ignores substring collision in author field",
			eventType: "issue.created",
			payload:   `{"uid":"` + otherUID + `","short_id":"0001","title":"Original issue","author":"member","status":"open","created_at":"2026-12-03T19:30:06.302Z"}`,
			issue:     excluded,
		},
		{
			name:      "ignores substring collision in JSON field names",
			eventType: "issue.created",
			payload:   `{"uid":"` + otherUID + `","short_id":"0001","title":"Original issue","author":"member","status":"open","created_at":"2026-12-03T19:30:06.302Z"}`,
			issue:     db.Issue{UID: "0000000000000000000000CREA", ShortID: "crea"},
		},
		{
			name:      "ignores matching short_id owned by another issue UID",
			eventType: "issue.created",
			payload:   `{"uid":"` + otherUID + `","short_id":"mber","title":"Other project issue","author":"member"}`,
			issue:     excluded,
		},
		{
			name:      "ignores matching paired link endpoint belonging to another issue UID",
			eventType: "issue.unlinked",
			payload:   `{"from_uid":"` + otherUID + `","from_short_id":"mber","to_uid":"00000000000000000000000002","to_short_id":"0002"}`,
			issue:     excluded,
		},
		{
			name:      "catches excluded short_id on own issue document",
			eventType: "issue.created",
			payload:   `{"uid":"` + excluded.UID + `","short_id":"mber","title":"Private"}`,
			issue:     excluded,
			wantField: "short_id",
			wantHit:   true,
		},
		{
			name:      "catches excluded to_short_id without paired UID",
			eventType: "issue.unlinked",
			payload:   `{"from_uid":"` + otherUID + `","from_short_id":"0001","to_short_id":"mber"}`,
			issue:     excluded,
			wantField: "to_short_id",
			wantHit:   true,
		},
		{
			name:      "catches excluded nested link to_short_id",
			eventType: "issue.created",
			payload:   `{"uid":"` + otherUID + `","short_id":"0001","links":[{"type":"blocks","to_short_id":"mber"}]}`,
			issue:     excluded,
			wantField: "to_short_id",
			wantHit:   true,
		},
		{
			name:      "catches excluded parent_short_id without parent_uid",
			eventType: "issue.closed",
			payload:   `{"reason":"done","parent_short_id":"mber"}`,
			issue:     excluded,
			wantField: "parent_short_id",
			wantHit:   true,
		},
		{
			name:      "catches excluded qualified evidence issue_ref",
			eventType: "issue.closed",
			payload:   `{"reason":"done","evidence":[{"type":"duplicate-of","issue_ref":"private-project#mber"}]}`,
			issue:     excluded,
			wantField: "issue_ref",
			wantHit:   true,
		},
		{
			name:      "catches excluded close.throttled cohort reference",
			eventType: "close.throttled",
			payload:   `{"reason":"sibling_burst","parent":"0001","cohort":["private-project#mber"]}`,
			issue:     excluded,
			wantField: "cohort",
			wantHit:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			field, hit, err := payloadDisclosesIssueShortID(tc.eventType, []byte(tc.payload), tc.issue)
			require.NoError(t, err)
			require.Equal(t, tc.wantHit, hit)
			require.Equal(t, tc.wantField, field)
		})
	}
}
