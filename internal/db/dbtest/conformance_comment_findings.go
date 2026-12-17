package dbtest

import (
	"encoding/json/v2"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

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
