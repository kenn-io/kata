package sqlitestore_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/uid"
)

// A comment retains its creation contributor after a different teammate edits it.
func TestCommentDisplaySurvivesEdit(t *testing.T) {
	ctx := t.Context()
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Discussion", Author: "actor"})
	require.NoError(t, err)
	comment, _, err := store.CreateComment(selection.WithRequest(ctx, "writer"), db.CreateCommentParams{IssueID: issue.ID, Author: "actor", Body: "Original"})
	require.NoError(t, err)
	require.NotNil(t, comment.AttributedTeammate)
	require.Equal(t, "writer", *comment.AttributedTeammate)
	edited, _, _, err := store.EditComment(selection.WithRequest(ctx, "editor"), db.EditCommentParams{IssueID: issue.ID, CommentUID: comment.UID, Actor: "actor", Body: "Edited"})
	require.NoError(t, err)
	require.NotNil(t, edited.AttributedTeammate)
	require.Equal(t, "writer", *edited.AttributedTeammate)
	comments, err := store.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.NotNil(t, comments[0].AttributedTeammate)
	require.Equal(t, "writer", *comments[0].AttributedTeammate)
}

func TestCommentGraphFindsMixedCaseReply(t *testing.T) {
	ctx := t.Context()
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Target", Author: "actor"})
	require.NoError(t, err)
	source, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Source", Author: "actor"})
	require.NoError(t, err)
	comment, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: target.ID, Author: "actor", Body: "Claim"})
	require.NoError(t, err)
	reply, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: source.ID, Author: "actor", Body: "Reply", ReplyToUID: comment.UID, ReplyKind: "reply"})
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `UPDATE comments SET reply_to_uid=? WHERE id=?`, strings.ToLower(comment.UID), reply.ID)
	require.NoError(t, err)
	graph, err := store.ReadCommentGraph(ctx, db.CommentGraphQuery{ProjectID: project.ID, SelectedIssueID: target.ID})
	require.NoError(t, err)
	require.Len(t, graph.Comments, 2)
}

func TestAdoptionRetainsCommentContributor(t *testing.T) {
	ctx := t.Context()
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Discussion", Author: "actor"})
	require.NoError(t, err)
	_, _, err = store.CreateComment(selection.WithRequest(ctx, "writer"), db.CreateCommentParams{IssueID: issue.ID, Author: "actor", Body: "note"})
	require.NoError(t, err)
	hubUID, err := uid.New()
	require.NoError(t, err)
	_, err = store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: project.ID, HubURL: "http://hub:7373", HubProjectID: 42, HubProjectUID: hubUID, ReplayHorizonEventID: 10, Actor: "actor"})
	require.NoError(t, err)
	comments, err := store.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.NotNil(t, comments[0].AttributedTeammate)
	require.Equal(t, "writer", *comments[0].AttributedTeammate)
}

func TestCommentGraphDoesNotGuessAmbiguousMovedTarget(t *testing.T) {
	ctx := t.Context()
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	sourceProject, err := store.CreateProject(ctx, "source")
	require.NoError(t, err)
	targetProject, err := store.CreateProject(ctx, "destination")
	require.NoError(t, err)
	source, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: sourceProject.ID, Title: "Source", Author: "actor"})
	require.NoError(t, err)
	target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: targetProject.ID, Title: "Target", Author: "actor"})
	require.NoError(t, err)
	comment, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: target.ID, Author: "actor", Body: "first"})
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `INSERT INTO comments(uid,issue_id,author,body,created_at) SELECT lower(uid),issue_id,author,'second',created_at FROM comments WHERE id=?`, comment.ID)
	require.NoError(t, err)
	reply, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: source.ID, Author: "actor", Body: "reply"})
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `UPDATE comments SET reply_to_uid=?,reply_kind='reply' WHERE id=?`, comment.UID, reply.ID)
	require.NoError(t, err)
	graph, err := store.ReadCommentGraph(ctx, db.CommentGraphQuery{ProjectID: sourceProject.ID, SelectedIssueID: source.ID})
	require.NoError(t, err)
	require.Nil(t, graph.Targets[comment.UID].Record, "ambiguous stored IDs must not select either target")
}

func TestCommentGraphFindsMixedCasePurgedTarget(t *testing.T) {
	ctx := t.Context()
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	source, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Source", Author: "actor"})
	require.NoError(t, err)
	target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Target", Author: "actor"})
	require.NoError(t, err)
	comment, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: target.ID, Author: "actor", Body: "target"})
	require.NoError(t, err)
	reply, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: source.ID, Author: "actor", Body: "reply", ReplyToUID: comment.UID, ReplyKind: "reply"})
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `UPDATE comments SET reply_to_uid=? WHERE id=?`, strings.ToLower(comment.UID), reply.ID)
	require.NoError(t, err)
	_, err = store.PurgeIssue(ctx, target.ID, "actor", nil)
	require.NoError(t, err)
	graph, err := store.ReadCommentGraph(ctx, db.CommentGraphQuery{ProjectID: project.ID, SelectedIssueID: source.ID})
	require.NoError(t, err)
	require.Equal(t, "removed", graph.Targets[strings.ToLower(comment.UID)].Status)
}

func TestSnapshotOnlyRestoresContributorsAndAcceptsInvalid(t *testing.T) {
	store, ctx, project := setupTestProject(t)
	_, err := store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:7373", HubProjectID: 42, HubProjectUID: project.UID, ReplayHorizonEventID: 1, Enabled: true})
	require.NoError(t, err)
	issueUID, validUID, invalidUID := newTestUID(t), newTestUID(t), newTestUID(t)
	payload := `{"uid":"` + issueUID + `","short_id":"` + shortID(issueUID) + `","title":"Discussion","body":"","author":"actor","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","comments":[` +
		`{"comment_uid":"` + validUID + `","author":"actor","teammate":"route","attributed_teammate":"writer","body":"valid","created_at":"2026-05-23T12:00:01.000Z"},` +
		`{"comment_uid":"` + invalidUID + `","author":"actor","teammate":"route","attributed_teammate":{"invalid":true},"body":"invalid","created_at":"2026-05-23T12:00:02.000Z"}]}`
	event := remoteEvent(t, project.UID, project.Name, &issueUID, nil, "issue.snapshot", "actor", 100, payload)
	inserted, err := store.InsertRemoteEvent(ctx, project.ID, event)
	require.NoError(t, err)
	require.True(t, inserted)
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	issue, err := store.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	comments, err := store.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	require.Equal(t, "writer", *comments[0].AttributedTeammate)
	require.Empty(t, *comments[1].AttributedTeammate)
}
