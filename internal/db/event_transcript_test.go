package db

import (
	"strings"
	"testing"

	"go.kenn.io/kata/internal/transcript"
)

func TestStampEventTranscript(t *testing.T) {
	stamp := transcript.Stamp{Transcript: transcript.Transcript{Agent: "worker", SessionID: "session-1"}, Project: "example"}
	ctx := WithEventTranscript(t.Context(), stamp)
	for _, kind := range []string{"issue.updated", "issue.metadata_updated", "issue.labeled", "issue.unlabeled", "issue.priority_set", "issue.priority_cleared", "issue.linked", "issue.unlinked", "issue.links_changed", "issue.reopened", "issue.soft_deleted", "issue.restored", "issue.moved"} {
		got, err := StampEventTranscript(ctx, kind, "example", `{"x":1}`)
		if err != nil || !strings.Contains(got, `"session_id":"session-1"`) {
			t.Fatalf("%s: %s %v", kind, got, err)
		}
	}
	for _, test := range []struct{ kind, project, payload string }{{"issue.closed", "example", `{}`}, {"issue.updated", "other", `{}`}, {"issue.updated", "example", `{"transcript":{"agent":"existing"}}`}} {
		got, err := StampEventTranscript(ctx, test.kind, test.project, test.payload)
		if err != nil || got != test.payload {
			t.Fatalf("unexpected stamp: %s %v", got, err)
		}
	}
	gotRecurring, _ := StampEventTranscript(recurringWriteContext(ctx), "issue.updated", "example", `{}`)
	if gotRecurring != `{}` {
		t.Fatalf("recurring: %s", gotRecurring)
	}
	got, _ := StampEventTranscript(WithoutEventTeammate(ctx), "issue.updated", "example", `{}`)
	if got != `{}` {
		t.Fatalf("suppressed: %s", got)
	}
}
