package sqlitestore

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// A replayed comment keeps its stored identifier and reply target spelling
// through federation enrollment and materialization.
func TestFederationMaterializationKeepsReplayedCommentIdentity(t *testing.T) {
	ctx := t.Context()
	origin, err := Open(ctx, filepath.Join(t.TempDir(), "origin.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, origin.Close()) })
	target, err := Open(ctx, filepath.Join(t.TempDir(), "hub.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, target.Close()) })

	originProject, err := origin.CreateProject(ctx, "origin-project")
	require.NoError(t, err)
	originIssue, _, err := origin.CreateIssue(ctx, db.CreateIssueParams{ProjectID: originProject.ID, Title: "Task", Author: "tester"})
	require.NoError(t, err)
	originTarget, _, err := origin.CreateComment(ctx, db.CreateCommentParams{IssueID: originIssue.ID, Author: "tester", Body: "Target"})
	require.NoError(t, err)
	originReply, _, err := origin.CreateComment(ctx, db.CreateCommentParams{
		IssueID: originIssue.ID, Author: "tester", Body: "Reply", ReplyToUID: originTarget.UID, ReplyKind: "reply",
	})
	require.NoError(t, err)

	var imported []db.ImportRecord
	for record, err := range origin.ExportProjects(ctx, db.ExportFilter{ProjectID: &originProject.ID}) {
		require.NoError(t, err)
		exported := record
		imported = append(imported, &exported)
	}
	for record, err := range origin.ExportIssues(ctx, db.ExportFilter{ProjectID: &originProject.ID}) {
		require.NoError(t, err)
		exported := record
		imported = append(imported, &exported)
	}
	lowerTarget, lowerReply := strings.ToLower(originTarget.UID), strings.ToLower(originReply.UID)
	for record, err := range origin.ExportComments(ctx, db.ExportFilter{ProjectID: &originProject.ID}) {
		require.NoError(t, err)
		exported := record
		switch exported.UID {
		case originTarget.UID:
			exported.UID = lowerTarget
		case originReply.UID:
			exported.UID, exported.ReplyToUID = lowerReply, lowerTarget
		}
		imported = append(imported, &exported)
	}
	require.NoError(t, target.ImportReplay(ctx, imported, db.ImportOptions{}))
	project, err := target.ProjectByUID(ctx, originProject.UID)
	require.NoError(t, err)
	issue, err := target.IssueByUID(ctx, originIssue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	_, err = target.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)
	require.NoError(t, target.MaterializeFederatedProject(ctx, project.ID))

	comments, err := target.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	got := map[string]string{}
	for _, comment := range comments {
		got[comment.UID] = comment.ReplyToUID
	}
	require.Equal(t, map[string]string{lowerTarget: "", lowerReply: lowerTarget}, got)
}
