package db

import (
	"encoding/json/jsontext"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

const replyTestUID = "01AAAAAAAAAAAAAAAAAAAAAAAA"
const targetTestUID = "01BBBBBBBBBBBBBBBBBBBBBBBB"
const commentEditTime = "2026-10-07T12:00:00.123456789Z"

func TestFoldCommentReplySnapshotsAndEdits(t *testing.T) {
	for _, typ := range []string{"issue.commented", "issue.created", "issue.snapshot"} {
		t.Run(typ, func(t *testing.T) {
			comment := fmt.Sprintf(`{"comment_uid":%q,"author":"worker","teammate":"peer","body":"Original","created_at":"2026-10-07T11:00:00Z","reply_to_uid":%q,"reply_kind":"refute"}`, replyTestUID, targetTestUID)
			payload := comment
			if typ != "issue.commented" {
				payload = `{"uid":"issue-1","comments":[` + comment + `]}`
			}
			creation := testEvent(typ, 2, payload)
			edit := testEvent("issue.comment_edited", 3, fmt.Sprintf(`{"comment_uid":%q,"body":"Revised","edited_at":%q}`, replyTestUID, commentEditTime))
			got := FoldEvents([]FoldEvent{edit, creation}).Comments[replyTestUID]
			require.Equal(t, targetTestUID, got.ReplyToUID)
			require.Equal(t, "refute", got.ReplyKind)
			require.Equal(t, commentEditTime, got.EditedAt)
			require.Equal(t, "Revised", got.Body)
			edit.HLCPhysicalMS = 1
			got = FoldEvents([]FoldEvent{creation, edit}).Comments[replyTestUID]
			require.Equal(t, "worker", got.Author)
			require.Equal(t, targetTestUID, got.ReplyToUID)
			require.Equal(t, "Revised", got.Body)
			require.Equal(t, commentEditTime, got.EditedAt)
		})
	}
}

func TestFoldCommentFindingFields(t *testing.T) {
	finding := `"finding_severity":"major","finding_scope":"a.go:L1-L2","finding_key":"review-r1-1"`
	for _, typ := range []string{"issue.commented", "issue.created", "issue.snapshot"} {
		t.Run(typ, func(t *testing.T) {
			comment := fmt.Sprintf(`{"comment_uid":%q,"author":"worker","body":"Finding","created_at":"2026-10-07T11:00:00Z",%s}`, replyTestUID, finding)
			payload := comment
			if typ != "issue.commented" {
				payload = `{"uid":"issue-1","comments":[` + comment + `]}`
			}
			got := FoldEvents([]FoldEvent{testEvent(typ, 1, payload)}).Comments[replyTestUID]
			require.Equal(t, CommentFinding{FindingSeverity: "major", FindingScope: "a.go:L1-L2", FindingKey: "review-r1-1"}, got.CommentFinding)
			features, err := PayloadRequiredFeatures(typ, payload)
			require.NoError(t, err)
			require.Contains(t, features, CommentFindingsEventFeature)
		})
	}
	features, err := PayloadRequiredFeatures("issue.commented", fmt.Sprintf(`{"comment_uid":%q,"body":"Plain"}`, replyTestUID))
	require.NoError(t, err)
	require.NotContains(t, features, CommentFindingsEventFeature)
	acceptRisk := fmt.Sprintf(`{"comment_uid":%q,"body":"This accepted risk has a sufficiently detailed rationale.","reply_to_uid":%q,"reply_kind":"accept_risk"}`, replyTestUID, targetTestUID)
	for typ, payload := range map[string]string{"issue.commented": acceptRisk, "issue.snapshot": `{"comments":[` + acceptRisk + `]}`} {
		features, err := PayloadRequiredFeatures(typ, payload)
		require.NoError(t, err)
		require.Contains(t, features, CommentFindingsEventFeature, "an older peer would reject the accept_risk reply kind")
	}
	features, err = PayloadRequiredFeatures("issue.commented", fmt.Sprintf(`{"comment_uid":%q,"body":"Answer","reply_to_uid":%q,"reply_kind":"reply"}`, replyTestUID, targetTestUID))
	require.NoError(t, err)
	require.NotContains(t, features, CommentFindingsEventFeature)
	require.ErrorIs(t, ValidateFederationEntries("issue.commented", "event", jsontext.Value(`{"finding_severity":"critical"}`)), ErrFederationIngestValidation)
	require.ErrorIs(t, ValidateFederationEntries("issue.snapshot", "event", jsontext.Value(`{"comments":[{"finding_scope":"a.go"}]}`)), ErrFederationIngestValidation)
}

func TestFoldCommentSnapshotCarriesEditTime(t *testing.T) {
	payload := fmt.Sprintf(`{"uid":"issue-1","comments":[{"comment_uid":%q,"author":"worker","body":"Edited","created_at":"2026-10-07T11:00:00Z","edited_at":%q,"reply_to_uid":%q,"reply_kind":"reply"}]}`, replyTestUID, commentEditTime, targetTestUID)
	got := FoldEvents([]FoldEvent{testEvent("issue.snapshot", 1, payload)}).Comments[replyTestUID]
	require.Equal(t, commentEditTime, got.EditedAt)
	require.Equal(t, targetTestUID, got.ReplyToUID)
	require.Equal(t, "reply", got.ReplyKind)
}

func FuzzFederationCommentReplyValidation(f *testing.F) {
	f.Add(targetTestUID, "reply", commentEditTime)
	f.Add("short", "reply", commentEditTime)
	f.Add(targetTestUID, "answer", commentEditTime)
	f.Fuzz(func(t *testing.T, target, kind, edited string) {
		payload := fmt.Sprintf(`{"comment_uid":%q,"reply_to_uid":%q,"reply_kind":%q,"edited_at":%q}`, replyTestUID, target, kind, edited)
		standalone := ValidateFederationEntries("issue.commented", "event", jsontext.Value(payload))
		snapshot := ValidateFederationEntries("issue.snapshot", "event", jsontext.Value(`{"comments":[`+payload+`]}`))
		require.Equal(t, standalone == nil, snapshot == nil)
		if target == "short" || kind == "answer" || edited == "bad time" {
			require.ErrorIs(t, standalone, ErrFederationIngestValidation)
		}
	})
}

func TestFederationCommentReplyValidation(t *testing.T) {
	for _, payload := range []string{`{"reply_to_uid":42,"reply_kind":"reply"}`, `{"reply_to_uid":null,"reply_kind":"reply"}`, fmt.Sprintf(`{"comment_uid":%q,"reply_to_uid":%q,"reply_kind":"reply"}`, replyTestUID, replyTestUID), fmt.Sprintf(`{"comment_uid":%q,"reply_to_uid":%q,"reply_kind":"answer"}`, replyTestUID, targetTestUID), `{"edited_at":42}`, `{"edited_at":"bad"}`} {
		require.ErrorIs(t, ValidateFederationEntries("issue.commented", "event", jsontext.Value(payload)), ErrFederationIngestValidation, payload)
		require.ErrorIs(t, ValidateFederationEntries("issue.snapshot", "event", jsontext.Value(`{"comments":[`+payload+`]}`)), ErrFederationIngestValidation, payload)
	}
	for _, payload := range []string{`{"edited_at":42}`, `{"edited_at":"bad"}`} {
		require.ErrorIs(t, ValidateFederationEntries("issue.comment_edited", "event", jsontext.Value(payload)), ErrFederationIngestValidation)
	}
	for _, payload := range []string{`{}`, `{"reply_to_uid":null,"reply_kind":null,"edited_at":null}`} {
		require.NoError(t, ValidateFederationEntries("issue.commented", "event", jsontext.Value(payload)))
	}
}

func TestFoldReplyNotificationIsExplicitMetadataOnly(t *testing.T) {
	creation := testEvent("issue.created", 1, `{"uid":"issue-1","title":"Task","author":"worker"}`)
	reply := testEvent("issue.commented", 2, fmt.Sprintf(`{"comment_uid":%q,"body":"Answer","reply_to_uid":%q,"reply_kind":"reply"}`, replyTestUID, targetTestUID))
	state := FoldEvents([]FoldEvent{creation, reply})
	require.NotContains(t, string(state.IssueMetadata["issue-1"]), "notify.")
	notification := testEvent("issue.metadata_updated", 3, `{"diff":{"notify.worker":{"from":null,"to":{"state":"requested","re":"`+replyTestUID+`"}}}}`)
	linked := FoldEvents([]FoldEvent{creation, reply, notification})
	// An older producer omits the link, but the metadata event has the same effect.
	legacy := reply
	legacy.Payload = jsontext.Value(fmt.Sprintf(`{"comment_uid":%q,"body":"Answer"}`, replyTestUID))
	old := FoldEvents([]FoldEvent{creation, legacy, notification})
	require.Equal(t, old.IssueMetadata["issue-1"], linked.IssueMetadata["issue-1"])
	require.NotEmpty(t, linked.IssueMetadata["issue-1"])
}

func TestFederationFindingRationaleValidation(t *testing.T) {
	for _, typ := range []string{"issue.commented", "issue.snapshot"} {
		for _, body := range []string{"short", "This accepted risk has a sufficiently detailed rationale."} {
			entry := fmt.Sprintf(`{"comment_uid":%q,"reply_to_uid":%q,"reply_kind":"accept_risk","body":%q}`, replyTestUID, targetTestUID, body)
			if typ == "issue.snapshot" {
				entry = `{"comments":[` + entry + `]}`
			}
			err := ValidateFederationEntries(typ, "event", jsontext.Value(entry))
			if body == "short" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		}
	}
	require.NoError(t, ValidateFederationEntries("issue.comment_edited", "event", jsontext.Value(`{"comment_uid":"`+replyTestUID+`","body":"short"}`)))
	require.Error(t, ValidateFederationEntries("issue.comment_edited", "event", jsontext.Value(`{"comment_uid":"`+replyTestUID+`","reply_to_uid":"`+targetTestUID+`","reply_kind":"accept_risk","body":"short"}`)))
}

func TestFoldAcceptedRiskRejectsShortEdits(t *testing.T) {
	creation := testEvent("issue.commented", 2, fmt.Sprintf(`{"comment_uid":%q,"body":"This accepted risk has a sufficiently detailed rationale.","reply_to_uid":%q,"reply_kind":"accept_risk"}`, replyTestUID, targetTestUID))
	edit := testEvent("issue.comment_edited", 3, fmt.Sprintf(`{"comment_uid":%q,"body":"short"}`, replyTestUID))
	got := FoldEvents([]FoldEvent{creation, edit}).Comments[replyTestUID]
	require.Equal(t, "This accepted risk has a sufficiently detailed rationale.", got.Body)
}
