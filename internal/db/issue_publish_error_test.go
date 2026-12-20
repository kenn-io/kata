package db

import (
	"strings"
	"testing"
)

func TestIssuePublicationPendingErrorOmitsRepeatedAttemptID(t *testing.T) {
	const attemptUID = "attempt-example"
	err := &IssuePublicationPendingError{
		AttemptUID: attemptUID,
		Provider:   "notion",
		SourceKey:  "notion:source-example",
		IssueUID:   "issue-example",
		IssueRef:   "spoke-project#abc4",
		Phase:      "dispatching",
	}

	message := err.Error()
	if !strings.HasPrefix(message, "unresolved publication (dispatching);") {
		t.Fatalf("recovery message should begin with its phase, got %q", message)
	}
	if got := strings.Count(message, attemptUID); got != 1 {
		t.Fatalf("recovery message should include attempt ID only in --attempt, got %d occurrences in %q", got, message)
	}
	if !strings.Contains(message, "--attempt "+attemptUID) {
		t.Fatalf("recovery message should retain the --attempt argument, got %q", message)
	}
	if !strings.Contains(message, "--source-key notion:source-example") {
		t.Fatalf("recovery message must select the pending source: %q", message)
	}
	err.SourceKey = ""
	message = err.Error()
	if strings.Contains(message, "--source-key") || !strings.Contains(message, "--attempt "+attemptUID) {
		t.Fatalf("recovery message must omit the empty source and retain the attempt: %q", message)
	}
}

func TestIssuePublicationPendingErrorWithoutSourceKey(t *testing.T) {
	err := &IssuePublicationPendingError{Provider: "notion", IssueUID: "issue-example", AttemptUID: "attempt-example"}
	message := err.Error()
	if strings.Contains(message, "--source-key") {
		t.Fatalf("unexpected empty source selector: %s", message)
	}
	if !strings.Contains(message, "--attempt attempt-example") {
		t.Fatalf("recovery message must retain the attempt selector: %q", message)
	}
}
