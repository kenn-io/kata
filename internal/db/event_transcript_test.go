package db

import (
	"strings"
	"testing"

	"go.kenn.io/kata/internal/transcript"
)

func TestStampEventTranscript(t *testing.T) {
	stamp := transcript.Stamp{Transcript: transcript.Transcript{Agent: "worker", SessionID: "session-1"}, Project: "example"}
	ctx := WithEventTranscript(t.Context(), stamp)
	got, err := StampEventTranscript(ctx, "issue.updated", "example", `{"x":1}`)
	if err != nil || !strings.Contains(got, `"session_id":"session-1"`) {
		t.Fatalf("issue.updated: %s %v", got, err)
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
	got, _ = StampEventTranscript(WithoutEventTeammate(ctx), "issue.updated", "example", `{}`)
	if got != `{}` {
		t.Fatalf("suppressed: %s", got)
	}
}
