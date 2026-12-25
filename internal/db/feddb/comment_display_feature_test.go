package feddb

import (
	"strings"
	"testing"
)

// Peers must understand snapshots that cannot be reconstructed from routing.
func TestCommentDisplayFeature(t *testing.T) {
	for _, tc := range []struct {
		kind, payload string
		required      bool
	}{
		{"issue.snapshot", `{"comments":[{"teammate":"route","attributed_teammate":"writer"}]}`, true},
		{"issue.snapshot", `{"comments":[{"teammate":"route","attributed_teammate":""}]}`, true},
		{"issue.snapshot", `{"comments":[{"teammate":"route","attributed_teammate":"route"}]}`, false},
		{"issue.snapshot", `{"comments":[{"teammate":"route"}]}`, false},
		{"issue.moved", `{"comment_display_contributions":{"comment":"writer"}}`, true},
	} {
		got, err := PayloadRequiredFeatures(tc.kind, tc.payload)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(got, "comment_display_v1") != tc.required {
			t.Errorf("%s %s: features %q", tc.kind, tc.payload, got)
		}
	}
}
