package db

import (
	"encoding/json/jsontext"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/metadata"
)

func testEvent(eventType string, n int64, payload string) FoldEvent {
	return FoldEvent{
		UID:               fmt.Sprintf("event-%03d", n),
		OriginInstanceUID: "spoke-a",
		ProjectUID:        "project-1",
		IssueUID:          "issue-1",
		Type:              eventType,
		Actor:             "agent",
		HLCPhysicalMS:     n,
		HLCCounter:        0,
		CreatedAt:         "2026-05-23T12:00:00.000Z",
		Payload:           jsontext.Value(payload),
	}
}

func TestFoldMoveRetainsContributorForSnapshotBaseline(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.snapshot", 1, `{"comments":[{"comment_uid":"comment-1","author":"actor","teammate":"route","body":"note"}]}`),
		testEvent("issue.moved", 2, `{"to_project_uid":"destination","comment_display_contributions":{"comment-1":"writer"}}`),
	}
	assert.Equal(t, "writer", FoldEvents(events).Comments["comment-1"].AttributedTeammate)
}

func TestFold_OrderIndependentForDifferentIssueFields(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.updated", 3, `{"body":"new body"}`),
		testEvent("issue.created", 1, `{"uid":"issue-1","short_id":"abcd","title":"old","body":"old body","author":"agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`),
		testEvent("issue.updated", 2, `{"title":"new title","old_title":"old"}`),
	}

	got := FoldEvents(events)
	issue := got.Issues["issue-1"]
	assert.Equal(t, "new title", issue.Title)
	assert.Equal(t, "new body", issue.Body)
	assert.Equal(t, "open", issue.Status)
	assert.Equal(t, "abcd", issue.ShortID)
}

func TestFoldIssueUpdatedAppliesReplayCompleteScalars(t *testing.T) {
	priority := int64(3)
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","short_id":"abcd","title":"old","body":"old body","author":"agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","updated_at":"2026-05-23T12:00:00.000Z"}`),
		testEvent("issue.updated", 2, `{"title":"new","body":"new body","priority":3,"status":"closed","closed_reason":"done","closed_at":"2026-05-23T12:00:05.000Z","updated_at":"2026-05-23T12:00:06.000Z"}`),
	}

	got := FoldEvents(events)
	issue := got.Issues["issue-1"]
	assert.Equal(t, "new", issue.Title)
	assert.Equal(t, "new body", issue.Body)
	assert.Equal(t, &priority, issue.Priority)
	assert.Equal(t, "closed", issue.Status)
	require.NotNil(t, issue.ClosedReason)
	assert.Equal(t, "done", *issue.ClosedReason)
	require.NotNil(t, issue.ClosedAt)
	assert.Equal(t, "2026-05-23T12:00:05.000Z", *issue.ClosedAt)
	assert.Equal(t, "2026-05-23T12:00:06.000Z", issue.UpdatedAt)
}

func TestFoldIssueUpdatedHealsCreatedAtEarlier(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","short_id":"abcd","title":"t","body":"","author":"agent","status":"open","metadata":{},"created_at":"2026-05-10T10:00:00.000Z","updated_at":"2026-05-15T10:00:00.000Z"}`),
		testEvent("issue.updated", 2, `{"created_at":"2026-05-01T10:00:00.000Z","updated_at":"2026-05-15T10:00:00.000Z"}`),
	}

	got := FoldEvents(events)
	issue := got.Issues["issue-1"]
	assert.Equal(t, "2026-05-01T10:00:00.000Z", issue.CreatedAt,
		"issue.updated must heal created_at to the earlier corrected timestamp")
}

func TestFoldIssueUpdatedDoesNotPushCreatedAtLater(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","short_id":"abcd","title":"t","body":"","author":"agent","status":"open","metadata":{},"created_at":"2026-05-01T10:00:00.000Z","updated_at":"2026-05-15T10:00:00.000Z"}`),
		testEvent("issue.updated", 2, `{"created_at":"2026-05-10T10:00:00.000Z","updated_at":"2026-05-15T10:00:00.000Z"}`),
	}

	got := FoldEvents(events)
	issue := got.Issues["issue-1"]
	assert.Equal(t, "2026-05-01T10:00:00.000Z", issue.CreatedAt,
		"issue.updated must not push created_at later than the recorded creation time")
}

func TestFold_LifecycleOwnerPriorityLabelsLinksAndComments(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","short_id":"abcd","title":"t","body":"","author":"agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`),
		testEvent("issue.assigned", 2, `{"owner":"alice"}`),
		testEvent("issue.priority_set", 3, `{"priority":1}`),
		testEvent("issue.labeled", 4, `{"issue_uid":"issue-1","label":"bug"}`),
		testEvent("issue.linked", 5, `{"type":"related","from_uid":"issue-2","to_uid":"issue-1"}`),
		testEvent("issue.commented", 6, `{"comment_uid":"comment-1","author":"agent","body":"note","created_at":"2026-05-23T12:00:06.000Z"}`),
		testEvent("issue.closed", 7, `{"reason":"done","closed_at":"2026-05-23T12:00:07.000Z"}`),
		testEvent("issue.reopened", 8, `{"reopened_at":"2026-05-23T12:00:08.000Z"}`),
		testEvent("issue.priority_cleared", 9, `{"old_priority":1}`),
		testEvent("issue.unassigned", 10, `{"owner":null}`),
	}

	got := FoldEvents(events)
	issue := got.Issues["issue-1"]
	assert.Nil(t, issue.Owner)
	assert.Nil(t, issue.Priority)
	assert.Equal(t, "open", issue.Status)
	assert.Nil(t, issue.ClosedReason)
	assert.Nil(t, issue.ClosedAt)
	assert.True(t, got.Labels[FoldLabelKey{IssueUID: "issue-1", Label: "bug"}].Present)
	assert.True(t, got.Links[FoldLinkKey{FromUID: "issue-1", ToUID: "issue-2", Type: "related"}].Present)
	comment := got.Comments["comment-1"]
	assert.Equal(t, "issue-1", comment.IssueUID)
	assert.Equal(t, "note", comment.Body)
}

func TestFoldTimedAssignmentRenewsOnlyMatchingOwnerAndExpiry(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","short_id":"abcd","title":"t","body":"","author":"agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`),
		testEvent("issue.assigned", 2, `{"owner":"alice","assignment_expires_on":"2026-05-23T12:30:00.000Z"}`),
		testEvent("issue.assignment_renewed", 3, `{"owner":"alice","old_assignment_expires_on":"2026-05-23T12:30:00.000Z","assignment_expires_on":"2026-05-23T13:00:00.000Z"}`),
		testEvent("issue.assignment_renewed", 4, `{"owner":"alice","old_assignment_expires_on":"2026-05-23T12:30:00.000Z","assignment_expires_on":"2026-05-23T14:00:00.000Z"}`),
	}

	issue := FoldEvents(events).Issues["issue-1"]
	require.NotNil(t, issue.Owner)
	assert.Equal(t, "alice", *issue.Owner)
	require.NotNil(t, issue.AssignmentExpiresOn)
	assert.Equal(t, "2026-05-23T13:00:00.000Z", *issue.AssignmentExpiresOn,
		"a delayed renewal must not extend an assignment whose expiry has already changed")
}

func TestFoldTimedAssignmentExpiryIsConditional(t *testing.T) {
	tests := []struct {
		name   string
		events []FoldEvent
		owner  string
		expiry *string
	}{
		{
			name: "matching claim expires",
			events: []FoldEvent{
				testEvent("issue.assigned", 2, `{"owner":"alice","assignment_expires_on":"2026-05-23T12:30:00.000Z"}`),
				testEvent("issue.assignment_expired", 3, `{"previous_owner":"alice","owner":null,"assignment_expires_on":"2026-05-23T12:30:00.000Z"}`),
			},
		},
		{
			name: "replacement claim survives delayed expiry",
			events: []FoldEvent{
				testEvent("issue.assigned", 2, `{"owner":"alice","assignment_expires_on":"2026-05-23T12:30:00.000Z"}`),
				testEvent("issue.assigned", 3, `{"owner":"bob","assignment_expires_on":"2026-05-23T13:30:00.000Z"}`),
				testEvent("issue.assignment_expired", 4, `{"previous_owner":"alice","owner":null,"assignment_expires_on":"2026-05-23T12:30:00.000Z"}`),
			},
			owner:  "bob",
			expiry: new("2026-05-23T13:30:00.000Z"),
		},
		{
			name: "permanent assignment survives delayed expiry",
			events: []FoldEvent{
				testEvent("issue.assigned", 2, `{"owner":"alice","assignment_expires_on":"2026-05-23T12:30:00.000Z"}`),
				testEvent("issue.assigned", 3, `{"owner":"bob"}`),
				testEvent("issue.assignment_expired", 4, `{"previous_owner":"alice","owner":null,"assignment_expires_on":"2026-05-23T12:30:00.000Z"}`),
			},
			owner: "bob",
		},
		{
			name: "renewed assignment survives stale expiry",
			events: []FoldEvent{
				testEvent("issue.assigned", 2, `{"owner":"alice","assignment_expires_on":"2026-05-23T12:30:00.000Z"}`),
				testEvent("issue.assignment_renewed", 3, `{"owner":"alice","old_assignment_expires_on":"2026-05-23T12:30:00.000Z","assignment_expires_on":"2026-05-23T13:00:00.000Z"}`),
				testEvent("issue.assignment_expired", 4, `{"previous_owner":"alice","owner":null,"assignment_expires_on":"2026-05-23T12:30:00.000Z"}`),
			},
			owner:  "alice",
			expiry: new("2026-05-23T13:00:00.000Z"),
		},
	}

	created := testEvent("issue.created", 1, `{"uid":"issue-1","short_id":"abcd","title":"t","body":"","author":"agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			issue := FoldEvents(append([]FoldEvent{created}, tt.events...)).Issues["issue-1"]
			if tt.owner == "" {
				assert.Nil(t, issue.Owner)
			} else {
				require.NotNil(t, issue.Owner)
				assert.Equal(t, tt.owner, *issue.Owner)
			}
			assert.Equal(t, tt.expiry, issue.AssignmentExpiresOn)
		})
	}
}

func TestFoldExplicitOwnerMutationClearsTimedAssignment(t *testing.T) {
	for _, event := range []FoldEvent{
		testEvent("issue.assigned", 3, `{"owner":"bob"}`),
		testEvent("issue.unassigned", 3, `{"owner":null}`),
		testEvent("issue.updated", 3, `{"owner":"bob"}`),
	} {
		t.Run(event.Type, func(t *testing.T) {
			events := []FoldEvent{
				testEvent("issue.created", 1, `{"uid":"issue-1","short_id":"abcd","title":"t","body":"","author":"agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`),
				testEvent("issue.assigned", 2, `{"owner":"alice","assignment_expires_on":"2026-05-23T12:30:00.000Z"}`),
				event,
			}

			issue := FoldEvents(events).Issues["issue-1"]
			assert.Nil(t, issue.AssignmentExpiresOn)
		})
	}
}

func TestFoldClosePreservesOwnerWithoutExpiry(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","title":"task","author":"alice","status":"open"}`),
		testEvent("issue.assigned", 2, `{"owner":"alice","assignment_expires_on":"2026-05-23T12:30:00.000Z"}`),
		testEvent("issue.closed", 3, `{"reason":"done","closed_at":"2026-05-23T12:10:00.000Z"}`),
	}
	closed := FoldEvents(events).Issues["issue-1"]
	assert.Equal(t, new("alice"), closed.Owner)
	assert.Nil(t, closed.AssignmentExpiresOn)

	events = append(events,
		testEvent("issue.reopened", 4, `{"reopened_at":"2026-05-23T12:20:00.000Z"}`),
		testEvent("issue.assignment_expired", 5, `{"previous_owner":"alice","assignment_expires_on":"2026-05-23T12:30:00.000Z"}`),
	)
	reopened := FoldEvents(events).Issues["issue-1"]
	assert.Equal(t, "open", reopened.Status)
	assert.Equal(t, new("alice"), reopened.Owner)
	assert.Nil(t, reopened.AssignmentExpiresOn)
}

func TestFoldReopenAndRestoreReturnAnIssueToOpen(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","short_id":"abcd","title":"t","body":"","author":"agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","updated_at":"2026-05-23T12:00:00.000Z"}`),
		testEvent("issue.closed", 2, `{"reason":"done","closed_at":"2026-05-23T12:00:02.000Z"}`),
		testEvent("issue.reopened", 3, `{"reopened_at":"2026-05-23T12:00:03.000Z"}`),
		testEvent("issue.soft_deleted", 4, `{"deleted_at":"2026-05-23T12:00:04.000Z"}`),
		testEvent("issue.restored", 5, `{"restored_at":"2026-05-23T12:00:05.000Z"}`),
	}

	got := FoldEvents(events)
	issue := got.Issues["issue-1"]
	assert.Equal(t, "open", issue.Status)
	assert.Nil(t, issue.ClosedAt)
	assert.Nil(t, issue.DeletedAt)
}

func TestFoldClaimEventsAreAuditOnly(t *testing.T) {
	baselineEvents := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","short_id":"abcd","title":"t","body":"body","author":"agent","status":"open","metadata":{"area":"db"},"created_at":"2026-05-23T12:00:00.000Z","updated_at":"2026-05-23T12:00:00.000Z"}`),
		testEvent("issue.assigned", 2, `{"owner":"alice"}`),
		testEvent("issue.priority_set", 3, `{"priority":1}`),
		testEvent("issue.labeled", 4, `{"issue_uid":"issue-1","label":"bug"}`),
		testEvent("issue.linked", 5, `{"type":"related","from_uid":"issue-1","to_uid":"issue-2"}`),
		testEvent("issue.commented", 6, `{"comment_uid":"comment-1","author":"agent","body":"note","created_at":"2026-05-23T12:00:06.000Z"}`),
		testEvent("issue.metadata_updated", 7, `{"diff":{"area":{"from":"db","to":"federation"}}}`),
	}
	claimEvents := []FoldEvent{
		testEvent("claim.acquired", 8, `{"claim_uid":"claim-1","issue_uid":"issue-1","holder":"spoke-a","purpose":"edit"}`),
		testEvent("claim.released", 9, `{"claim_uid":"claim-1","issue_uid":"issue-1","reason":"done"}`),
		testEvent("claim.expired", 10, `{"claim_uid":"claim-1","issue_uid":"issue-1","reason":"expired"}`),
		testEvent("claim.force_released", 11, `{"claim_uid":"claim-1","issue_uid":"issue-1","reason":"operator"}`),
		testEvent("claim.violated", 12, `{"claim_uid":"claim-1","issue_uid":"issue-1","reason":"conflict"}`),
	}

	want := FoldEvents(baselineEvents)
	got := FoldEvents(append(baselineEvents, claimEvents...))

	assert.Equal(t, want, got)
}

func TestFoldLabelAndLinkUsePayloadUpdatedAtWhenPresent(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","short_id":"abcd","title":"t","body":"","author":"agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","updated_at":"2026-05-23T12:00:00.000Z"}`),
		testEvent("issue.labeled", 2, `{"issue_uid":"issue-1","label":"bug","updated_at":"2026-05-23T12:00:01.000Z"}`),
		testEvent("issue.linked", 3, `{"issue_uid":"issue-1","type":"related","from_uid":"issue-1","to_uid":"issue-2","updated_at":"2026-05-23T12:00:02.000Z"}`),
	}
	events[1].CreatedAt = "2026-05-23T13:00:00.000Z"
	events[2].CreatedAt = "2026-05-23T14:00:00.000Z"

	got := FoldEvents(events)

	assert.Equal(t, "2026-05-23T12:00:02.000Z", got.Issues["issue-1"].UpdatedAt)
}

func TestFoldLinksChangedAddsBlocksLinks(t *testing.T) {
	changed := testEvent("issue.links_changed", 2,
		`{"blocks_added_uids":["issue-2"],"updated_at":"2026-05-23T12:00:02.000Z"}`)
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","short_id":"abcd","title":"t","body":"","author":"agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","updated_at":"2026-05-23T12:00:00.000Z"}`),
		changed,
	}

	got := FoldEvents(events)

	assert.True(t, got.Links[FoldLinkKey{FromUID: "issue-1", ToUID: "issue-2", Type: "blocks"}].Present)
	assert.Equal(t, "2026-05-23T12:00:02.000Z", got.Issues["issue-1"].UpdatedAt)
}

func TestFoldParentLinksAreSingleChildLWWRegister(t *testing.T) {
	t.Run("issue.linked parent events", func(t *testing.T) {
		events := []FoldEvent{
			testEvent("issue.linked", 3, `{"type":"parent","from_uid":"issue-1","to_uid":"parent-b"}`),
			testEvent("issue.linked", 2, `{"type":"parent","from_uid":"issue-1","to_uid":"parent-a"}`),
		}

		got := FoldEvents(events)

		assert.False(t, got.Links[FoldLinkKey{FromUID: "issue-1", ToUID: "parent-a", Type: "parent"}].Present)
		assert.True(t, got.Links[FoldLinkKey{FromUID: "issue-1", ToUID: "parent-b", Type: "parent"}].Present)
	})

	t.Run("issue.links_changed parent_set events", func(t *testing.T) {
		events := []FoldEvent{
			testEvent("issue.links_changed", 2, `{"issue_uid":"issue-1","parent_set_uid":"parent-a"}`),
			testEvent("issue.links_changed", 3, `{"issue_uid":"issue-1","parent_set_uid":"parent-b"}`),
		}

		got := FoldEvents(events)

		assert.False(t, got.Links[FoldLinkKey{FromUID: "issue-1", ToUID: "parent-a", Type: "parent"}].Present)
		assert.True(t, got.Links[FoldLinkKey{FromUID: "issue-1", ToUID: "parent-b", Type: "parent"}].Present)
	})

	for _, tc := range []struct {
		name     string
		issueUID string
		seed     FoldEvent
	}{
		{"created incoming link", "parent-a", testEvent("issue.created", 1, `{"links":[{"type":"parent","to_issue_uid":"issue-1","incoming":true}]}`)},
		{"move snapshot", "issue-1", testEvent("issue.moved", 1, `{"to_project_uid":"project-1","snapshot":{"links":[{"type":"parent","to_issue_uid":"parent-a"}]}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seed := tc.seed
			seed.IssueUID = tc.issueUID
			replace := testEvent("issue.links_changed", 2, `{"parent_set_uid":"parent-b"}`)
			replace.IssueUID = "issue-1"

			got := FoldEvents([]FoldEvent{seed, replace})

			old, ok := got.Links[FoldLinkKey{FromUID: "issue-1", ToUID: "parent-a", Type: "parent"}]
			assert.True(t, ok)
			assert.False(t, old.Present)
			assert.True(t, got.Links[FoldLinkKey{FromUID: "issue-1", ToUID: "parent-b", Type: "parent"}].Present)
		})
	}
}

func TestFoldIssueSnapshotEstablishesIssueStateAndBaselineComments(t *testing.T) {
	priority := int64(2)
	owner := "alice"
	events := []FoldEvent{
		testEvent("issue.snapshot", 10, `{
			"uid":"issue-1",
			"short_id":"abcd",
			"title":"snapshotted",
			"body":"body",
			"author":"alice",
			"owner":"alice",
			"priority":2,
			"status":"closed",
			"closed_reason":"done",
			"closed_at":"2026-05-23T12:00:10.000Z",
			"deleted_at":"2026-05-23T12:00:11.000Z",
			"metadata":{"area":"db"},
			"labels":["area:db"],
			"links":[{"type":"related","to_issue_uid":"issue-2"}],
			"comments":[{"comment_uid":"comment-1","author":"bob","body":"baseline note","created_at":"2026-05-23T12:00:12.000Z"}],
			"created_at":"2026-05-23T12:00:00.000Z"
		}`),
	}

	got := FoldEvents(events)
	issue := got.Issues["issue-1"]
	assert.Equal(t, "abcd", issue.ShortID)
	assert.Equal(t, "snapshotted", issue.Title)
	assert.Equal(t, "body", issue.Body)
	assert.Equal(t, "alice", issue.Author)
	assert.Equal(t, &owner, issue.Owner)
	assert.Equal(t, &priority, issue.Priority)
	assert.Equal(t, "closed", issue.Status)
	require.NotNil(t, issue.ClosedReason)
	assert.Equal(t, "done", *issue.ClosedReason)
	require.NotNil(t, issue.DeletedAt)
	assert.True(t, got.Labels[FoldLabelKey{IssueUID: "issue-1", Label: "area:db"}].Present)
	assert.True(t, got.Links[FoldLinkKey{FromUID: "issue-1", ToUID: "issue-2", Type: "related"}].Present)
	comment := got.Comments["comment-1"]
	assert.Equal(t, "issue-1", comment.IssueUID)
	assert.Equal(t, "bob", comment.Author)
	assert.Equal(t, "baseline note", comment.Body)
	require.JSONEq(t, `{"area":"db"}`, string(got.IssueMetadata["issue-1"]))
}

func TestFold_MetadataDiffsTreatTopLevelNullAsDeletion(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","short_id":"abcd","title":"t","body":"","author":"agent","status":"open","metadata":{"area":"api"},"created_at":"2026-05-23T12:00:00.000Z"}`),
		testEvent("issue.metadata_updated", 2, `{"diff":{"area":{"from":"api","to":"ui"},"gone":{"from":"x","to":null}}}`),
	}

	got := FoldEvents(events)
	require.JSONEq(t, `{"area":"ui"}`, string(got.IssueMetadata["issue-1"]))
}

func TestFold_PRStateDoesNotCloseIssue(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","status":"open","metadata":{"work.pr_state":"open"}}`),
		testEvent("issue.metadata_updated", 2, `{"diff":{"work.pr_state":{"from":"open","to":"merged"}}}`),
	}
	got := FoldEvents(events)
	require.JSONEq(t, `{"work.pr_state":"merged"}`, string(got.IssueMetadata["issue-1"]))
	assert.Equal(t, "open", got.Issues["issue-1"].Status)
	events = append(events, testEvent("issue.metadata_updated", 3, `{"diff":{"work.pr_state":{"from":"merged","to":null}}}`))
	assert.JSONEq(t, `{}`, string(FoldEvents(events).IssueMetadata["issue-1"]))
}

func TestFold_MetadataDiffsMergeNestedObjectPaths(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","short_id":"abcd","title":"t","body":"","author":"agent","status":"open","metadata":{"settings":{"theme":"dark","size":1}},"created_at":"2026-05-23T12:00:00.000Z"}`),
		testEvent("issue.metadata_updated", 2, `{"diff":{"settings":{"from":{"size":1},"to":{"size":2}}}}`),
	}

	got := FoldEvents(events)
	require.JSONEq(t, `{"settings":{"theme":"dark","size":2}}`, string(got.IssueMetadata["issue-1"]))
}

func TestFold_MetadataDiffsPreserveNestedNull(t *testing.T) {
	got := FoldEvents([]FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","metadata":{"settings":{"theme":"dark","size":1}}}`),
		testEvent("issue.metadata_updated", 2, `{"diff":{"settings":{"from":{"size":1},"to":{"size":null}}}}`),
	})
	require.JSONEq(t, `{"settings":{"theme":"dark","size":null}}`, string(got.IssueMetadata["issue-1"]))
}

func TestFold_MetadataDiffsProduceDeterministicJSON(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","short_id":"abcd","title":"t","body":"","author":"agent","status":"open","metadata":{"z":1},"created_at":"2026-05-23T12:00:00.000Z"}`),
		testEvent("issue.metadata_updated", 2, `{"diff":{"a":{"from":null,"to":{"z":2,"a":1}},"m":{"from":null,"to":3}}}`),
	}

	for range 100 {
		got := FoldEvents(events)
		assert.Equal(t, `{"a":{"a":1,"z":2},"m":3,"z":1}`, string(got.IssueMetadata["issue-1"]))
	}
}

func TestFold_CommentDuplicateKeepsFirstAndWarns(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","short_id":"abcd","title":"t","body":"","author":"agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`),
		testEvent("issue.commented", 2, `{"comment_uid":"comment-1","author":"agent","body":"first","created_at":"2026-05-23T12:00:01.000Z"}`),
		testEvent("issue.commented", 3, `{"comment_uid":"comment-1","author":"agent","body":"second","created_at":"2026-05-23T12:00:02.000Z"}`),
	}

	got := FoldEvents(events)
	assert.Equal(t, "first", got.Comments["comment-1"].Body)
	require.Len(t, got.Warnings, 1)
}

func TestFold_CommentEditOverwritesBodyOnly(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","short_id":"abcd","title":"t","body":"","author":"agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`),
		testEvent("issue.commented", 2, `{"comment_uid":"comment-1","author":"agent","body":"token=leaked","created_at":"2026-05-23T12:00:01.000Z"}`),
		testEvent("issue.comment_edited", 3, `{"comment_uid":"comment-1","body":"[redacted]","edited_at":"2026-05-23T12:00:02.000Z"}`),
	}

	got := FoldEvents(events)
	comment := got.Comments["comment-1"]
	assert.Equal(t, "agent", comment.Author)
	assert.Equal(t, "[redacted]", comment.Body)
	assert.Equal(t, "2026-05-23T12:00:01.000Z", comment.CreatedAt)
	assert.Empty(t, got.Warnings)
}

func TestFoldCommentTeammateSurvivesEdit(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.commented", 1, `{"comment_uid":"comment-1","author":"coordinator","teammate":"reviewer-7","body":"first","created_at":"2026-09-13T12:00:00Z"}`),
		testEvent("issue.comment_edited", 2, `{"comment_uid":"comment-1","body":"revised"}`),
	}
	got := FoldEvents(events).Comments["comment-1"]
	require.Equal(t, "coordinator", got.Author)
	require.Equal(t, "reviewer-7", got.Teammate)
	require.Equal(t, "revised", got.Body)
}

func TestFoldMovedHydratesPartialIssueBaseline(t *testing.T) {
	for _, event := range []FoldEvent{
		testEvent("issue.commented", 2, `{"comment_uid":"comment-1","body":"discussion","author":"worker"}`),
		testEvent("issue.updated", 2, `{"title":"newer title"}`),
	} {
		t.Run(event.Type, func(t *testing.T) {
			move := testEvent("issue.moved", 3, `{"issue_uid":"issue-1","to_project_uid":"project-2","to_short_id":"efgh","snapshot":{"uid":"issue-1","title":"baseline title","body":"baseline body","author":"worker","status":"open","created_at":"2026-05-23T12:00:00.000Z"}}`)
			projection := FoldEvents([]FoldEvent{event, move})
			issue := projection.Issues["issue-1"]
			require.Equal(t, "baseline body", issue.Body)
			require.Equal(t, "worker", issue.Author)
			require.Equal(t, "project-2", issue.ProjectUID)
			if event.Type == "issue.updated" {
				require.Equal(t, "newer title", issue.Title)
			} else {
				require.Equal(t, "baseline title", issue.Title)
			}
		})
	}
}

// A snapshot merges with the project's own label history, so a spoke label the
// hub had not yet received survives a baseline refresh.
func TestFoldSnapshotKeepsUnsentSpokeLabel(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","title":"title"}`),
		testEvent("issue.labeled", 2, `{"label":"spoke-only"}`),
		testEvent("issue.snapshot", 3, `{"uid":"issue-1","title":"title"}`),
	}
	require.True(t, FoldEvents(events).Labels[FoldLabelKey{IssueUID: "issue-1", Label: "spoke-only"}].Present)
}

func TestFoldClockTieBreakers(t *testing.T) {
	base := FoldClock{HLCPhysicalMS: 10, HLCCounter: 2, OriginInstanceUID: "a", EventUID: "a"}
	assert.Less(t, CompareClock(base, FoldClock{HLCPhysicalMS: 10, HLCCounter: 2, OriginInstanceUID: "b", EventUID: "a"}), 0)
	assert.Less(t, CompareClock(base, FoldClock{HLCPhysicalMS: 10, HLCCounter: 2, OriginInstanceUID: "a", EventUID: "b"}), 0)
	assert.Greater(t, CompareClock(base, FoldClock{HLCPhysicalMS: 9, HLCCounter: 99, OriginInstanceUID: "z", EventUID: "z"}), 0)
}

func TestFold_ChecklistConcurrentEdits(t *testing.T) {
	const a = `{"id":"01K1KATA000000000000000001","text":"Review","done":false}`
	const tick = `{"id":"01K1KATA000000000000000001","text":"Review","done":true}`
	const b = `{"id":"01K1KATA000000000000000002","text":"Ship","done":false}`
	change := func(n int64, to string) FoldEvent {
		return testEvent("issue.metadata_updated", n, `{"diff":{"checklist":{"from":[`+a+`],"to":`+to+`,"merge":"item_id"}}}`)
	}
	create := testEvent("issue.created", 1, `{"uid":"issue-1","metadata":{"checklist":[`+a+`]}}`)
	const renamed = `{"id":"01K1KATA000000000000000001","text":"Read","done":false}`
	const both = `{"id":"01K1KATA000000000000000001","text":"Read","done":true}`
	for _, tc := range []struct{ name, first, second, want string }{
		{"tick then add", "[" + tick + "]", "[" + a + "," + b + "]", "[" + tick + "," + b + "]"},
		{"add then tick", "[" + a + "," + b + "]", "[" + tick + "]", "[" + tick + "," + b + "]"},
		{"rename and tick", "[" + renamed + "]", "[" + tick + "]", "[" + both + "]"},
		{"remove and add", "[]", "[" + a + "," + b + "]", "[" + b + "]"},
		{"add and clear", "[" + a + "," + b + "]", "null", "[" + b + "]"},
		{"remove then tick", "[]", "[" + tick + "]", "[]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := FoldEvents([]FoldEvent{create, change(2, tc.first), change(3, tc.second)})
			require.JSONEq(t, `{"checklist":`+tc.want+`}`, string(got.IssueMetadata["issue-1"]))
		})
	}
}

func TestFold_OtherArraysStayAtomic(t *testing.T) {
	const first = `{"from":null,"to":[{"id":"a"}]}`
	const second = `{"from":null,"to":[{"id":"b"}]}`
	got := FoldEvents([]FoldEvent{
		testEvent("project.metadata_updated", 1, `{"diff":{"checklist":`+first+`}}`),
		testEvent("project.metadata_updated", 2, `{"diff":{"checklist":`+second+`}}`),
		testEvent("issue.metadata_updated", 3, `{"diff":{"custom":`+first+`}}`),
		testEvent("issue.metadata_updated", 4, `{"diff":{"custom":`+second+`}}`),
	})
	require.JSONEq(t, `{"checklist":[{"id":"b"}]}`, string(got.ProjectMetadata["project-1"]))
	require.JSONEq(t, `{"custom":[{"id":"b"}]}`, string(got.IssueMetadata["issue-1"]))
}

func TestFold_ChecklistReplay(t *testing.T) {
	const a = `{"id":"a","done":false,"note":null}`
	const tick = `{"id":"a","done":true,"note":null}`
	const noted = `{"id":"a","done":false,"note":"ready"}`
	const b = `{"id":"b"}`
	const c = `{"id":"c"}`
	const d = `{"id":"d"}`
	const abc = "[" + a + "," + b + "," + c + "]"
	const ab = "[" + a + "," + b + "]"
	const ba = "[" + b + "," + a + "]"
	for _, tc := range []struct{ name, current, from, to, want string }{
		{"set empty checklist", "{}", "null", "[]", `{"checklist":[]}`},
		{"clear then tick", "{}", "[" + a + "]", "[" + tick + "]", "{}"},
		{"unchanged null", `{"checklist":[` + noted + "]}", "[" + a + "]", "[" + tick + "]", `{"checklist":[{"id":"a","done":true,"note":"ready"}]}`},
		{"insert after tick", `{"checklist":[` + tick + "," + b + "]}", ab, "[" + a + "," + c + "," + b + "]", `{"checklist":[` + tick + "," + c + "," + b + "]}"},
		{"set null after tick", `{"checklist":[{"id":"a","done":true,"note":"ready"}]}`, "[" + noted + "]", "[" + a + "]", `{"checklist":[` + tick + "]}"},
		{"add null after tick", `{"checklist":[{"id":"a","done":true}]}`, `[{"id":"a","done":false}]`, "[" + a + "]", `{"checklist":[` + tick + "]}"},
		{"duplicate IDs replace", `{"checklist":[` + c + "]}", ab, "[" + b + "," + b + "]", `{"checklist":[` + b + "," + b + "]}"},
		{"uncontested reorder", `{"checklist":` + ab + "}", ab, ba, `{"checklist":` + ba + "}"},
		{"move deleted item", `{"checklist":[` + c + "," + b + "]}", "[" + a + "," + b + "," + c + "]", "[" + b + "," + a + "," + c + "]", `{"checklist":[` + c + "," + b + "]}"},
		{"reorder after tick and add", `{"checklist":[` + c + "," + tick + "," + b + "]}", ab, ba, `{"checklist":[` + c + "," + tick + "," + b + "]}"},
		{"reorder after append", `{"checklist":[` + a + "," + b + "," + c + "," + d + "]}", abc, "[" + a + "," + c + "," + b + "]", `{"checklist":[` + a + "," + b + "," + c + "," + d + "]}"},
		{"tick after reorder", `{"checklist":` + ba + "}", ab, "[" + tick + "," + b + "]", `{"checklist":[` + b + "," + tick + "]}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := FoldEvents([]FoldEvent{
				testEvent("issue.created", 1, `{"uid":"issue-1","metadata":`+tc.current+`}`),
				testEvent("issue.metadata_updated", 2, `{"diff":{"checklist":{"from":`+tc.from+`,"to":`+tc.to+`,"merge":"item_id"}}}`),
			})
			require.JSONEq(t, tc.want, string(got.IssueMetadata["issue-1"]))
		})
	}
}

// Older builds saved whole lists without the merge mark, so a later edit may
// depend on an earlier one having replaced the list.
func TestFold_UnmarkedChecklistChangesReplaceWholesale(t *testing.T) {
	const a = `{"id":"a","done":false}`
	const b = `{"id":"b","done":false}`
	const tick = `{"id":"b","done":true}`
	const c = `{"id":"c","done":false}`
	change := func(n int64, from, to string) FoldEvent {
		return testEvent("issue.metadata_updated", n, `{"diff":{"checklist":{"from":[`+from+`],"to":[`+to+`]}}}`)
	}
	got := FoldEvents([]FoldEvent{
		testEvent("issue.created", 1, `{"uid":"issue-1","metadata":{"checklist":[`+a+","+b+`]}}`),
		change(2, a+","+b, a),
		change(3, a+","+b, a+","+b+","+c),
		change(4, a+","+b+","+c, a+","+tick+","+c),
	})
	require.JSONEq(t, `{"checklist":[`+a+","+tick+","+c+`]}`, string(got.IssueMetadata["issue-1"]))
}

func TestMarshalIssueMetadataUpdatePayload_MarksChecklistMerge(t *testing.T) {
	change := metadata.KeyDiff{To: jsontext.Value(`[]`)}
	got, err := MarshalIssueMetadataUpdatePayload(
		map[string]metadata.KeyDiff{"checklist": change, "custom": change}, 2, "2026-05-23T12:00:00.000Z")
	require.NoError(t, err)
	require.JSONEq(t, `{"diff":{"checklist":{"from":null,"to":[],"merge":"item_id"},"custom":{"from":null,"to":[]}},
		"revision_new":2,"updated_at":"2026-05-23T12:00:00.000Z"}`, string(got))
}

func TestFoldDropsCloseFieldsWhenIssueEndsUpOpen(t *testing.T) {
	t.Run("legacy import update without status after reopen", func(t *testing.T) {
		got := FoldEvents([]FoldEvent{
			testEvent("issue.created", 1, `{"uid":"issue-1","title":"Task","status":"open"}`),
			testEvent("issue.closed", 2, `{"reason":"wontfix","closed_at":"2026-05-23T12:00:02.000Z"}`),
			testEvent("issue.reopened", 3, `{}`),
			testEvent("issue.updated", 4, `{"closed_reason":"done","closed_at":"2026-05-23T12:00:04.000Z"}`),
		}).Issues["issue-1"]
		require.Equal(t, "open", got.Status)
		require.Nil(t, got.ClosedReason)
		require.Nil(t, got.ClosedAt)
	})

	t.Run("update to open without nulling close fields", func(t *testing.T) {
		got := FoldEvents([]FoldEvent{
			testEvent("issue.created", 1, `{"uid":"issue-1","title":"Task","status":"closed","closed_reason":"done","closed_at":"2026-05-23T12:00:01.000Z"}`),
			testEvent("issue.updated", 2, `{"status":"open"}`),
		}).Issues["issue-1"]
		require.Equal(t, "open", got.Status)
		require.Nil(t, got.ClosedReason)
		require.Nil(t, got.ClosedAt)
	})

	t.Run("snapshot and restated open issues drop stray close fields", func(t *testing.T) {
		for _, typ := range []string{"issue.snapshot", RepeatedImportEventType} {
			got := FoldEvents([]FoldEvent{
				testEvent(typ, 1, `{"uid":"issue-1","title":"Task","status":"open","closed_reason":"done","closed_at":"2026-05-23T12:00:01.000Z"}`),
			}).Issues["issue-1"]
			require.Equal(t, "open", got.Status)
			require.Nil(t, got.ClosedReason)
			require.Nil(t, got.ClosedAt)
		}
	})
}

func TestImportedIssueUpdatedPayloadEmitsStatusWithCloseFields(t *testing.T) {
	t1 := time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	wontfix := "wontfix"
	done := "done"

	t.Run("closed reason and time change includes status", func(t *testing.T) {
		raw, err := ImportedIssueUpdatedPayload("todoist:proj", "td-1",
			Issue{Title: "Task", Status: "closed", ClosedReason: &wontfix, ClosedAt: &t1, CreatedAt: t1, UpdatedAt: t1},
			ImportItem{Title: "Task", Status: "closed", ClosedReason: &done, ClosedAt: &t2, CreatedAt: t1, UpdatedAt: t2},
		)
		require.NoError(t, err)
		require.JSONEq(t, `{
			"source":"todoist:proj","external_id":"td-1","updated_at":"2026-05-23T12:01:00.000Z",
			"status":"closed","closed_reason":"done","closed_at":"2026-05-23T12:01:00.000Z",
			"assignment_expires_on":null
		}`, raw)
	})

	t.Run("closed time only change includes status and reason", func(t *testing.T) {
		raw, err := ImportedIssueUpdatedPayload("todoist:proj", "td-1",
			Issue{Title: "Task", Status: "closed", ClosedReason: &done, ClosedAt: &t1, CreatedAt: t1, UpdatedAt: t1},
			ImportItem{Title: "Task", Status: "closed", ClosedReason: &done, ClosedAt: &t2, CreatedAt: t1, UpdatedAt: t2},
		)
		require.NoError(t, err)
		require.JSONEq(t, `{
			"source":"todoist:proj","external_id":"td-1","updated_at":"2026-05-23T12:01:00.000Z",
			"status":"closed","closed_reason":"done","closed_at":"2026-05-23T12:01:00.000Z",
			"assignment_expires_on":null
		}`, raw)
	})

	t.Run("imported completion clears intervening timed assignment during fold", func(t *testing.T) {
		raw, err := ImportedIssueUpdatedPayload("todoist:proj", "td-1",
			Issue{Title: "Task", Status: "closed", ClosedReason: &wontfix, ClosedAt: &t1, CreatedAt: t1, UpdatedAt: t1},
			ImportItem{Title: "Task", Status: "closed", ClosedReason: &done, ClosedAt: &t2, CreatedAt: t1, UpdatedAt: t2},
		)
		require.NoError(t, err)
		got := FoldEvents([]FoldEvent{
			testEvent("issue.created", 1, `{"uid":"issue-1","title":"Task","status":"open"}`),
			testEvent("issue.closed", 2, `{"reason":"wontfix","closed_at":"2026-05-23T12:00:00.000Z"}`),
			testEvent("issue.reopened", 3, `{}`),
			testEvent("issue.assigned", 4, `{"owner":"worker","assignment_expires_on":"2026-05-23T13:00:00.000Z"}`),
			testEvent("issue.updated", 5, raw),
		}).Issues["issue-1"]
		require.Equal(t, "closed", got.Status)
		require.NotNil(t, got.Owner)
		require.Equal(t, "worker", *got.Owner)
		require.Nil(t, got.AssignmentExpiresOn, "imported completion must clear intervening temporary assignment expiry")
	})

	t.Run("content only edit omits status and close fields", func(t *testing.T) {
		raw, err := ImportedIssueUpdatedPayload("todoist:proj", "td-1",
			Issue{Title: "Old", Status: "closed", ClosedReason: &done, ClosedAt: &t1, CreatedAt: t1, UpdatedAt: t1},
			ImportItem{Title: "New", Status: "closed", ClosedReason: &done, ClosedAt: &t1, CreatedAt: t1, UpdatedAt: t2},
		)
		require.NoError(t, err)
		require.JSONEq(t, `{
			"source":"todoist:proj","external_id":"td-1","updated_at":"2026-05-23T12:01:00.000Z",
			"title":"New","old_title":"Old"
		}`, raw)
	})
}
