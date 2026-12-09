package dbtest

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate/selection"
)

func checkCommentDisplay(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Discussion", Author: "actor"})
	require.NoError(t, err)
	created, _, err := store.CreateComment(selection.WithRequest(ctx, "writer"), db.CreateCommentParams{IssueID: issue.ID, Author: "actor", Teammate: "route", Body: "original", IdempotencyKey: "display-retry", IdempotencyFingerprint: "fixture"})
	require.NoError(t, err)
	require.NotNil(t, created.AttributedTeammate)
	require.Equal(t, "writer", *created.AttributedTeammate)
	edited, _, _, err := store.EditComment(selection.WithRequest(ctx, "editor"), db.EditCommentParams{IssueID: issue.ID, CommentUID: created.UID, Actor: "actor", Body: "edited"})
	require.NoError(t, err)
	require.NotNil(t, edited.AttributedTeammate)
	require.Equal(t, "writer", *edited.AttributedTeammate)
	comments, err := store.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.NotNil(t, comments[0].AttributedTeammate)
	require.Equal(t, "writer", *comments[0].AttributedTeammate)
	retry, err := store.LookupCommentIdempotency(ctx, issue.UID, "display-retry", time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.NotNil(t, retry)
	require.NotNil(t, retry.Comment.AttributedTeammate)
	require.Equal(t, "writer", *retry.Comment.AttributedTeammate)

	_, err = store.EnableProjectFederation(ctx, project.ID, "actor")
	require.NoError(t, err)
	page, err := store.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, Limit: 100, Features: db.SupportedEventFeatures})
	require.NoError(t, err)
	var snapshotID int64
	for _, event := range page.Events {
		if event.Type == "issue.snapshot" {
			snapshotID = event.ID
		}
	}
	require.NotZero(t, snapshotID)
	cursor := snapshotID - 1
	oldFeatures := strings.TrimSuffix(db.SupportedEventFeatures, ","+db.CommentDisplayEventFeature)
	_, err = store.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, AfterID: cursor, Limit: 1, Features: oldFeatures})
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	page, err = store.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, AfterID: cursor, Limit: 1, Features: db.SupportedEventFeatures})
	require.NoError(t, err)
	require.Equal(t, snapshotID, page.NextAfterID)
	require.Contains(t, page.RequiredFeatures, db.CommentDisplayEventFeature)
	return nil
}

func checkCommentDisplayMovedExport(t *testing.T, store db.Storage, backend Backend) error {
	ctx := t.Context()
	source, err := store.CreateProject(ctx, "source")
	require.NoError(t, err)
	destination, err := store.CreateProject(ctx, "destination")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "Discussion", Author: "actor"})
	require.NoError(t, err)
	_, _, err = store.CreateComment(selection.WithRequest(ctx, "writer"), db.CreateCommentParams{IssueID: issue.ID, Author: "actor", Teammate: "route", Body: "note"})
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: destination.ID, IfMatchRev: issue.Revision, Actor: "actor"})
	require.NoError(t, err)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: source.ID, Actor: "actor"})
	require.NoError(t, err)
	_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: source.ID, Actor: "actor"})
	require.NoError(t, err)
	filter := db.ExportFilter{ProjectID: &destination.ID}
	records, err := CollectImportRecords(ctx, store, filter)
	require.NoError(t, err)
	events, err := collectExport(store.ExportEvents(ctx, filter))
	require.NoError(t, err)
	restored := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, restored.Close()) })
	require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
	restoredIssue, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	comments, err := restored.CommentsByIssue(ctx, restoredIssue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.NotNil(t, comments[0].AttributedTeammate)
	require.Equal(t, "writer", *comments[0].AttributedTeammate)
	restoredEvents, err := collectExport(restored.ExportEvents(ctx, db.ExportFilter{}))
	require.NoError(t, err)
	require.Len(t, restoredEvents, len(events), "restore must not synthesize contributor events")
	return nil
}

func checkCommentIdempotencyImportedCase(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Discussion", Author: "actor"})
	require.NoError(t, err)
	comment, _, err := store.CreateComment(selection.WithRequest(ctx, "writer"), db.CreateCommentParams{IssueID: issue.ID, Author: "actor", Body: "original", IdempotencyKey: "case-retry", IdempotencyFingerprint: "fixture"})
	require.NoError(t, err)
	records, err := CollectImportRecords(ctx, store, db.ExportFilter{})
	require.NoError(t, err)
	for _, record := range records {
		if c, ok := record.(*db.CommentExport); ok && c.ID == comment.ID {
			c.UID = strings.ToLower(comment.UID)
		}
	}
	require.NoError(t, store.ImportReplay(ctx, records, db.ImportOptions{}))
	retry, err := store.LookupCommentIdempotency(ctx, issue.UID, "case-retry", time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.NotNil(t, retry)
	require.Equal(t, strings.ToLower(comment.UID), retry.Comment.UID)
	require.Equal(t, "writer", *retry.Comment.AttributedTeammate)
	return nil
}

func checkCommentIdempotencyImportedAmbiguousCase(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Discussion", Author: "actor"})
	require.NoError(t, err)
	comment, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "actor", Body: "original", IdempotencyKey: "case-retry", IdempotencyFingerprint: "fixture"})
	require.NoError(t, err)
	records, err := CollectImportRecords(ctx, store, db.ExportFilter{})
	require.NoError(t, err)
	for _, record := range records {
		if c, ok := record.(*db.CommentExport); ok && c.ID == comment.ID {
			lower := strings.ToLower(comment.UID)
			first := strings.IndexFunc(comment.UID, func(r rune) bool { return r >= 'A' && r <= 'Z' })
			require.NotEqual(t, -1, first)
			mixed := comment.UID[:first] + lower[first:first+1] + comment.UID[first+1:]
			require.NotEqual(t, lower, mixed)
			c.UID = lower
			duplicate := *c
			duplicate.ID++
			duplicate.UID = mixed
			duplicate.Body = "other"
			records = append(records, &duplicate)
		}
	}
	require.NoError(t, store.ImportReplay(ctx, records, db.ImportOptions{}))
	retry, err := store.LookupCommentIdempotency(ctx, issue.UID, "case-retry", time.Now().Add(-time.Hour))
	require.ErrorContains(t, err, "comment idempotency match comment: not found")
	require.Nil(t, retry)
	return nil
}
