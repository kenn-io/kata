package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate/selection"
)

func checkCommentFindingReuseReceipt(t *testing.T, store db.Storage, backend Backend) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-source")
	require.NoError(t, err)
	destination, err := store.CreateProject(ctx, "example-destination")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "reviewer", Title: "Review"})
	require.NoError(t, err)
	params := db.CreateCommentParams{IssueID: issue.ID, Author: "reviewer", Teammate: "route", Body: "Finding", FindingSeverity: "major", FindingKey: "finding-one", ValidateReply: true}
	finding, _, err := store.CreateComment(selection.WithRequest(ctx, "writer"), params)
	require.NoError(t, err)
	require.NotNil(t, finding.AttributedTeammate)
	require.Equal(t, "writer", *finding.AttributedTeammate)
	params.Body = "Reposted finding"
	_, _, err = store.CreateComment(ctx, params)
	duplicate, ok := errors.AsType[*db.DuplicateFindingError](err)
	require.True(t, ok, "%v", err)
	require.Equal(t, finding.UID, duplicate.Comment.UID)
	assert.Equal(t, finding.AttributedTeammate, duplicate.Comment.AttributedTeammate)
	params.IdempotencyKey, params.IdempotencyFingerprint = "retry", "request-fingerprint"
	_, _, err = store.CreateComment(ctx, params)
	duplicate, ok = errors.AsType[*db.DuplicateFindingError](err)
	require.True(t, ok, "%v", err)
	require.Equal(t, finding.UID, duplicate.Comment.UID)
	assert.Equal(t, finding.AttributedTeammate, duplicate.Comment.AttributedTeammate)
	match, err := store.LookupCommentIdempotency(ctx, issue.UID, "retry", time.Now().Add(-db.IdempotencyWindow))
	require.NoError(t, err)
	require.NotNil(t, match)
	require.Equal(t, finding.UID, match.Comment.UID)
	require.Equal(t, finding.AttributedTeammate, match.Comment.AttributedTeammate)
	require.Equal(t, "request-fingerprint", match.Fingerprint)
	if backend.OpenSame != nil {
		other := backend.OpenSame(t, store)
		reopened, err := other.LookupCommentIdempotency(ctx, issue.UID, "retry", time.Now().Add(-db.IdempotencyWindow))
		require.NoError(t, err)
		require.NotNil(t, reopened)
		require.Equal(t, match.Fingerprint, reopened.Fingerprint)
	}
	expired, err := store.LookupCommentIdempotency(ctx, issue.UID, "retry", time.Now().Add(time.Minute))
	require.NoError(t, err)
	require.Nil(t, expired)
	// Seed a receipt older than the replay window, then reuse that key. The
	// successful repost must replace the expired receipt with its new request.
	beginner := store.(interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	})
	tx, err := beginner.BeginTx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, db.SaveCommentReuseReceipt(ctx, tx, issue.UID, "expired-key", "old-fingerprint", finding.UID, time.Now().Add(-8*24*time.Hour)))
	require.NoError(t, tx.Commit())
	expired, err = store.LookupCommentIdempotency(ctx, issue.UID, "expired-key", time.Now().Add(-db.IdempotencyWindow))
	require.NoError(t, err)
	require.Nil(t, expired)
	params.IdempotencyKey, params.IdempotencyFingerprint = "expired-key", "new-fingerprint"
	_, _, err = store.CreateComment(ctx, params)
	require.ErrorAs(t, err, &duplicate)
	refreshed, err := store.LookupCommentIdempotency(ctx, issue.UID, "expired-key", time.Now().Add(-db.IdempotencyWindow))
	require.NoError(t, err)
	require.NotNil(t, refreshed)
	require.Equal(t, "new-fingerprint", refreshed.Fingerprint)
	comments, err := store.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	var commentEvents int
	for event, err := range store.ExportEvents(ctx, db.ExportFilter{}) {
		require.NoError(t, err)
		if event.Type == "issue.commented" {
			commentEvents++
		}
	}
	require.Equal(t, 1, commentEvents)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: project.ID, ToProjectID: destination.ID, IfMatchRev: issue.Revision, Actor: "reviewer"})
	require.NoError(t, err)
	match, err = store.LookupCommentIdempotency(ctx, issue.UID, "retry", time.Now().Add(-db.IdempotencyWindow))
	require.NoError(t, err)
	require.NotNil(t, match)
	require.Equal(t, finding.UID, match.Comment.UID)
	other, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "reviewer", Title: "Other review"})
	require.NoError(t, err)
	otherParams := db.CreateCommentParams{IssueID: other.ID, Author: "reviewer", Body: "Finding", FindingSeverity: "major", FindingKey: "finding", ValidateReply: true}
	_, _, err = store.CreateComment(ctx, otherParams)
	require.NoError(t, err)
	otherParams.IdempotencyKey, otherParams.IdempotencyFingerprint = "retry", "other-fingerprint"
	_, _, err = store.CreateComment(ctx, otherParams)
	require.ErrorAs(t, err, &duplicate)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: project.ID, Actor: "reviewer", Force: true})
	require.NoError(t, err)
	_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: project.ID, Actor: "reviewer"})
	require.NoError(t, err)
	match, err = store.LookupCommentIdempotency(ctx, issue.UID, "retry", time.Now().Add(-db.IdempotencyWindow))
	require.NoError(t, err)
	require.NotNil(t, match, "purging the source project keeps the moved issue's receipt")
	for record, err := range store.ExportMeta(ctx) {
		require.NoError(t, err)
		require.NotContains(t, record.Key, db.CommentReceiptPrefix+other.UID+".")
	}
	_, err = store.PurgeIssue(ctx, issue.ID, "reviewer", nil)
	require.NoError(t, err)
	for record, err := range store.ExportMeta(ctx) {
		require.NoError(t, err)
		require.NotContains(t, record.Key, db.CommentReceiptPrefix+issue.UID+".")
	}
	return nil
}

func checkCommentFindingPersistence(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "reviewer", Title: "Example issue"})
	require.NoError(t, err)
	other, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "reviewer", Title: "Other issue"})
	require.NoError(t, err)

	has, err := store.HasBlockerFindings(ctx, issue.ID)
	require.NoError(t, err)
	require.False(t, has)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: other.ID, Author: "reviewer", Body: "blocker", FindingSeverity: db.FindingSeverityBlocker})
	require.NoError(t, err)
	has, err = store.HasBlockerFindings(ctx, issue.ID)
	require.NoError(t, err)
	require.False(t, has)
	has, err = store.HasBlockerFindings(ctx, other.ID)
	require.NoError(t, err)
	require.True(t, has)

	params := db.CreateCommentParams{
		IssueID: issue.ID, Author: "reviewer", Body: "The parser drops this value.", ValidateReply: true,
		FindingSeverity: "major", FindingScope: "internal/parser.go:10-20", FindingKey: "review-r1-1",
	}
	finding, event, err := store.CreateComment(ctx, params)
	require.NoError(t, err)
	require.Equal(t, "major", finding.FindingSeverity)
	require.Equal(t, "internal/parser.go:10-20", finding.FindingScope)
	require.Equal(t, "review-r1-1", finding.FindingKey)
	var payload struct {
		Severity string `json:"finding_severity"`
		Scope    string `json:"finding_scope"`
		Key      string `json:"finding_key"`
	}
	require.NoError(t, json.Unmarshal([]byte(event.Payload), &payload))
	require.Equal(t, "major", payload.Severity)
	require.Equal(t, "internal/parser.go:10-20", payload.Scope)
	require.Equal(t, "review-r1-1", payload.Key)

	comments, err := store.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, finding, comments[0])

	// The same key on the same issue names the existing finding; another
	// issue keeps its own key space.
	params.Body = "The parser drops this value again."
	_, _, err = store.CreateComment(ctx, params)
	duplicate, ok := errors.AsType[*db.DuplicateFindingError](err)
	require.True(t, ok, "duplicate key error: %v", err)
	require.Equal(t, finding.UID, duplicate.Comment.UID)
	params.IssueID = other.ID
	_, _, err = store.CreateComment(ctx, params)
	require.NoError(t, err)

	// Federated history can contain two distinct roots with the same key.
	params.IssueID = issue.ID
	params.ValidateReply = false
	_, _, err = store.CreateComment(ctx, params)
	require.NoError(t, err)
	params.ValidateReply = true
	_, _, err = store.CreateComment(ctx, params)
	require.ErrorIs(t, err, db.ErrAmbiguousFindingKey)
	comments, err = store.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2, "ambiguous retry must preserve both findings")

	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "owner", Body: "Replaced.", ValidateReply: true, ReplyToUID: finding.UID, ReplyKind: "supersede"})
	require.NoError(t, err, "supersede does not require 40 characters")

	short := db.CreateCommentParams{
		IssueID: issue.ID, Author: "owner", Body: "Accepted.", ValidateReply: true,
		ReplyToUID: finding.UID, ReplyKind: db.ReplyKindAcceptRisk,
	}
	_, _, err = store.CreateComment(ctx, short)
	require.ErrorIs(t, err, db.ErrCommentReplyInvalid)
	plain, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "owner", Body: "Not a finding"})
	require.NoError(t, err)
	accepted := short
	accepted.Body = "The parser path only runs in the offline importer, which nobody uses."
	accepted.ReplyToUID = plain.UID
	_, _, err = store.CreateComment(ctx, accepted)
	require.ErrorIs(t, err, db.ErrCommentReplyInvalid, "accepted risk must target a finding")
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "owner", Body: "A plain reply first", ValidateReply: true, ReplyToUID: finding.UID, ReplyKind: "reply"})
	require.NoError(t, err)
	accepted.ReplyToUID = finding.UID
	reply, _, err := store.CreateComment(ctx, accepted)
	require.NoError(t, err, "a plain reply by the same author must not block accepting the risk")
	require.Equal(t, db.ReplyKindAcceptRisk, reply.ReplyKind)
	edit := db.EditCommentParams{IssueID: issue.ID, CommentUID: reply.UID, Actor: "owner", Body: "ok", ValidateFinding: true}
	_, _, _, err = store.EditComment(ctx, edit)
	require.ErrorIs(t, err, db.ErrCommentReplyInvalid, "a local edit must keep the accepted-risk rationale")
	edit.Body = "Only the offline importer reaches the parser path, and it is retired."
	_, _, changed, err := store.EditComment(ctx, edit)
	require.NoError(t, err)
	require.True(t, changed)
	_, _, changed, err = store.EditComment(ctx, db.EditCommentParams{IssueID: issue.ID, CommentUID: finding.UID, Actor: "reviewer", Body: "ok", ValidateFinding: true})
	require.NoError(t, err, "a finding root has no rationale minimum")
	require.True(t, changed)

	exported, err := collectExport(store.ExportComments(ctx, db.ExportFilter{ProjectID: &project.ID}))
	require.NoError(t, err)
	byUID := map[string]db.CommentExport{}
	for _, comment := range exported {
		byUID[comment.UID] = comment
	}
	require.Equal(t, "major", byUID[finding.UID].FindingSeverity)
	require.Equal(t, "internal/parser.go:10-20", byUID[finding.UID].FindingScope)
	require.Equal(t, "review-r1-1", byUID[finding.UID].FindingKey)
	require.Equal(t, db.ReplyKindAcceptRisk, byUID[reply.UID].ReplyKind)

	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "reviewer", Body: "Reply finding", ReplyToUID: plain.UID, ReplyKind: "reply", FindingSeverity: "nit"})
	require.ErrorIs(t, err, db.ErrCommentReplyInvalid, "the store applies the finding validator")
	return nil
}

func checkBlockerOnlyCloseFence(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "blocker-fence")
	require.NoError(t, err)
	other, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "tester", Title: "Other"})
	require.NoError(t, err)
	for _, tc := range []struct {
		name      string
		wantStale bool
	}{
		{"unrelated", false}, {"blocker added", true}, {"existing blocker", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "tester", Title: tc.name})
			require.NoError(t, err)
			addBlocker := func() {
				_, _, e := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "reviewer", Body: "blocker", FindingSeverity: db.FindingSeverityBlocker})
				require.NoError(t, e)
			}
			if tc.name == "existing blocker" {
				addBlocker()
			}
			fence, err := db.CloseVerificationFence(ctx, store, project.ID)
			require.NoError(t, err)
			if tc.name == "blocker added" {
				addBlocker()
			} else {
				_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: other.ID, Author: "reviewer", Body: "unrelated"})
				require.NoError(t, err)
			}
			_, _, changed, err := store.CloseIssueGuarded(ctx, db.CloseIssueParams{IssueID: issue.ID, Reason: "done", Actor: "tester", Message: "Close after checking the blocker fence.", VerificationFenceEventID: &fence, BlockerOnlyFence: true})
			if tc.wantStale {
				require.ErrorIs(t, err, db.ErrVerificationStale)
				require.False(t, changed)
			} else {
				require.NoError(t, err)
				require.True(t, changed)
			}
		})
	}
	return nil
}
