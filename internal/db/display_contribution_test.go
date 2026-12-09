package db

import "testing"

func TestDisplayContribution(t *testing.T) {
	tests := []struct{ name, kind, payload, want string }{
		{"explicit", "issue.commented", `{"teammate":"route","attributed_teammate":"writer"}`, "writer"},
		{"empty suppresses fallback", "issue.commented", `{"teammate":"route","attributed_teammate":""}`, ""},
		{"invalid suppresses fallback", "issue.commented", `{"teammate":"route","attributed_teammate":"bad handle"}`, ""},
		{"legacy comment", "issue.commented", `{"teammate":"route"}`, "route"},
		{"legacy create", "issue.created", `{"metadata":{"teammate":"route"}}`, "route"},
		{"edit has no fallback", "issue.comment_edited", `{"teammate":"route"}`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DisplayContribution(tt.kind, []byte(tt.payload)); got != tt.want {
				t.Fatalf("DisplayContribution() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFoldRetainsCommentContributor(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.commented", 1, `{"comment_uid":"comment-1","author":"a","teammate":"route","attributed_teammate":"writer","body":"old"}`),
		testEvent("issue.comment_edited", 2, `{"comment_uid":"comment-1","body":"new","attributed_teammate":"editor"}`),
	}
	if got := FoldEvents(events).Comments["comment-1"].AttributedTeammate; got != "writer" {
		t.Fatalf("contributor = %q, want writer", got)
	}
}

func TestDisplayForCaseVariants(t *testing.T) {
	values := map[string]string{"01ARZ3NDEKTSV4RRFFQ69G5FAV": "one", "01arz3ndektsv4rrffq69g5fav": "two"}
	if got, ok := DisplayFor(values, "01ARZ3NDEKTSV4RRFFQ69G5FAV"); !ok || got != "one" {
		t.Fatalf("exact = %q, %v", got, ok)
	}
	if _, ok := DisplayFor(values, "01Arz3ndektsv4rrffq69g5fav"); ok {
		t.Fatal("ambiguous match")
	}
}
