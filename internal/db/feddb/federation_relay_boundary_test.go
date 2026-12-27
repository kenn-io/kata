package feddb

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

func TestRelayEventPeerProjects(t *testing.T) {
	const issueUID = "00000000000000000000000001"
	const commentUID = "00000000000000000000000002"
	const ownIssueUID = "00000000000000000000000005"
	const otherIssueUID = "00000000000000000000000004"
	peer := db.Issue{ProjectUID: "peer"}
	related := issueUID
	ownIssue := ownIssueUID
	lookup := db.NewEventIssueLookup(func(uid string) (db.Issue, error) {
		if uid == issueUID {
			return peer, nil
		}
		if uid == ownIssueUID {
			return db.Issue{ProjectUID: "own"}, nil
		}
		if uid == otherIssueUID {
			return db.Issue{ProjectUID: "other"}, nil
		}
		return db.Issue{}, db.ErrNotFound
	}, func(_, ref string) (db.Issue, error) {
		if ref == issueUID {
			return peer, nil
		}
		return db.Issue{}, db.ErrNotFound
	}, func(uid string) (db.Issue, error) {
		if uid == commentUID {
			return peer, nil
		}
		return db.Issue{}, db.ErrNotFound
	})
	cases := []struct {
		name, kind, payload string
		related, issue      *string
		want                map[string]bool
	}{
		{"comment related issue", "issue.commented", `{"comment_uid":"` + commentUID + `","reply_to_uid":"00000000000000000000000003","reply_kind":"reply"}`, &related, nil, map[string]bool{"peer": false}},
		{"created", "issue.created", `{"links":[{"to_issue_uid":"` + issueUID + `"}]}`, nil, nil, map[string]bool{"peer": true}},
		{"unresolved link", "issue.created", `{"links":[{"to_issue_uid":"00000000000000000000000003"}]}`, nil, nil, map[string]bool{"": true}},
		{"comment reply", "issue.commented", `{"reply_to_uid":"` + commentUID + `","reply_kind":"reply"}`, nil, nil, map[string]bool{"peer": false}},
		{"missing comment reply", "issue.commented", `{"reply_to_uid":"00000000000000000000000003","reply_kind":"reply"}`, nil, nil, map[string]bool{}},
		{"metadata notification", "issue.created", `{"metadata":{"` + notification.MetadataKey("recipient") + `":{"re":"` + commentUID + `"}}}`, nil, nil, map[string]bool{"peer": false}},
		{"moved snapshot notification", "issue.moved", `{"snapshot":{"metadata":{"` + notification.MetadataKey("recipient") + `":{"re":"` + commentUID + `"}}}}`, nil, nil, map[string]bool{"peer": false}},
		{"link added", "issue.linked", `{"from_uid":"` + ownIssueUID + `","to_uid":"` + otherIssueUID + `"}`, nil, &ownIssue, map[string]bool{"own": true, "other": true}},
		{"link removed", "issue.unlinked", `{"from_uid":"` + ownIssueUID + `","to_uid":"` + otherIssueUID + `"}`, nil, &ownIssue, map[string]bool{"own": true, "other": true}},
		{"subject belongs to peer", "issue.updated", `{}`, nil, &related, map[string]bool{"peer": false}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projects := map[string]bool{}
			err := RelayEventPeerProjects(db.RemoteEvent{ProjectUID: "own", Type: tc.kind, Payload: jsontext.Value(tc.payload), RelatedIssueUID: tc.related, IssueUID: tc.issue}, lookup, func(uid string, link bool) error { projects[uid] = link; return nil })
			require.NoError(t, err)
			require.Equal(t, tc.want, projects)
		})
	}
}

func TestRelaySeedFilterWithholdsDependentEvents(t *testing.T) {
	const (
		withheldUID   = "01000000000000000000000001"
		dependentUID  = "01000000000000000000000002"
		cleanUID      = "01000000000000000000000003"
		privatePeerID = "01000000000000000000000009"
	)
	var filter RelaySeedFilter
	ptr := func(s string) *string { return &s }
	crosses := func(ev db.RemoteEvent) (bool, error) {
		return ev.EventUID == "ev-create-withheld", nil
	}

	skip, err := filter.ShouldSkipLocalEvent(db.RemoteEvent{
		EventUID: "ev-create-withheld",
		Type:     "issue.created",
		IssueUID: ptr(withheldUID),
		Payload:  jsontext.Value(`{"links":[{"to_issue_uid":"` + privatePeerID + `"}]}`),
	}, crosses)
	require.NoError(t, err)
	require.True(t, skip, "crossing creation must be withheld")
	require.True(t, filter.IsWithheld(withheldUID))

	// Follow-up unlink, update, and comment on the withheld issue must also be skipped.
	for _, ev := range []db.RemoteEvent{
		{
			EventUID:        "ev-unlink-withheld",
			Type:            "issue.unlinked",
			IssueUID:        ptr(withheldUID),
			RelatedIssueUID: ptr(privatePeerID),
			Payload:         jsontext.Value(`{"from_uid":"` + withheldUID + `","to_uid":"` + privatePeerID + `"}`),
		},
		{
			EventUID: "ev-edit-withheld",
			Type:     "issue.updated",
			IssueUID: ptr(withheldUID),
			Payload:  jsontext.Value(`{"body":"edited"}`),
		},
		{
			EventUID: "ev-comment-withheld",
			Type:     "issue.commented",
			IssueUID: ptr(withheldUID),
			Payload:  jsontext.Value(`{"body":"comment"}`),
		},
	} {
		skip, err := filter.ShouldSkipLocalEvent(ev, crosses)
		require.NoError(t, err)
		require.True(t, skip, "follow-up %s on withheld issue must be skipped", ev.Type)
	}

	// Another issue created with a link to the withheld issue becomes withheld too.
	skip, err = filter.ShouldSkipLocalEvent(db.RemoteEvent{
		EventUID: "ev-create-dependent",
		Type:     "issue.created",
		IssueUID: ptr(dependentUID),
		Payload:  jsontext.Value(`{"links":[{"to_issue_uid":"` + withheldUID + `"}]}`),
	}, crosses)
	require.NoError(t, err)
	require.True(t, skip)
	require.True(t, filter.IsWithheld(dependentUID))

	skip, err = filter.ShouldSkipLocalEvent(db.RemoteEvent{
		EventUID: "ev-edit-dependent",
		Type:     "issue.updated",
		IssueUID: ptr(dependentUID),
		Payload:  jsontext.Value(`{"body":"dependent edit"}`),
	}, crosses)
	require.NoError(t, err)
	require.True(t, skip)

	// Unrelated clean issue events are not withheld.
	skip, err = filter.ShouldSkipLocalEvent(db.RemoteEvent{
		EventUID: "ev-create-clean",
		Type:     "issue.created",
		IssueUID: ptr(cleanUID),
		Payload:  jsontext.Value(`{}`),
	}, crosses)
	require.NoError(t, err)
	require.False(t, skip)
	require.False(t, filter.IsWithheld(cleanUID))

	skip, err = filter.ShouldSkipLocalEvent(db.RemoteEvent{
		EventUID: "ev-edit-clean",
		Type:     "issue.updated",
		IssueUID: ptr(cleanUID),
		Payload:  jsontext.Value(`{"body":"clean edit"}`),
	}, crosses)
	require.NoError(t, err)
	require.False(t, skip)

	// Closing a clean issue with duplicate-of pointing to a withheld issue is skipped,
	// without marking the already-introduced clean issue withheld.
	skip, err = filter.ShouldSkipLocalEvent(db.RemoteEvent{
		EventUID: "ev-close-clean-dup-withheld",
		Type:     "issue.closed",
		IssueUID: ptr(cleanUID),
		Payload:  jsontext.Value(`{"evidence":[{"type":"duplicate-of","issue_ref":"` + withheldUID + `"}]}`),
	}, crosses)
	require.NoError(t, err)
	require.True(t, skip)
	require.False(t, filter.IsWithheld(cleanUID))

	// A later clean snapshot introducing the withheld issue clears its withheld state.
	filter.ObserveIntroduced(db.RemoteEvent{
		EventUID: "ev-snapshot-withheld",
		Type:     "issue.snapshot",
		IssueUID: ptr(withheldUID),
		Payload:  jsontext.Value(`{}`),
	})
	require.False(t, filter.IsWithheld(withheldUID))
	skip, err = filter.ShouldSkipLocalEvent(db.RemoteEvent{
		EventUID: "ev-edit-after-snapshot",
		Type:     "issue.updated",
		IssueUID: ptr(withheldUID),
		Payload:  jsontext.Value(`{"body":"after snapshot"}`),
	}, crosses)
	require.NoError(t, err)
	require.False(t, skip)
}
