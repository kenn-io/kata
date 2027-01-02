package dbtest

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
)

// Two issues in one subtree can carry the same imported identity when they live
// in different projects. Neither collides with the target alone, so the move
// must compare the whole subtree.
func checkIssueMoveMappingCollisionWithinTree(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	parentProject, err := store.CreateProject(ctx, "move-parent-project")
	require.NoError(t, err)
	childProject, err := store.CreateProject(ctx, "move-child-project")
	require.NoError(t, err)
	target, err := store.CreateProject(ctx, "move-target-project")
	require.NoError(t, err)
	parent, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: parentProject.ID, Title: "Parent task", Author: "worker"})
	require.NoError(t, err)
	child, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: childProject.ID, Title: "Child task", Author: "worker"})
	require.NoError(t, err)
	_, err = store.CreateLink(ctx, db.CreateLinkParams{FromIssueID: child.ID, ToIssueID: parent.ID, Type: "parent", Author: "worker"})
	require.NoError(t, err)
	for _, issue := range []db.Issue{parent, child} {
		_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{
			Source: "connector", ExternalID: "same-task", ObjectType: "issue", ProjectID: issue.ProjectID, IssueID: &issue.ID,
		})
		require.NoError(t, err)
	}
	parent, err = store.IssueByID(ctx, parent.ID)
	require.NoError(t, err)
	move := db.MoveIssueProjectIn{IssueID: parent.ID, FromProjectID: parentProject.ID, ToProjectID: target.ID, IfMatchRev: parent.Revision, Actor: "worker"}

	_, err = store.MoveIssueProject(ctx, move)
	var collision *db.ProjectMergeImportMappingCollisionError
	require.ErrorAs(t, err, &collision)
	require.NotNil(t, collision)
	require.Equal(t, []db.ProjectMergeImportMappingCollision{{Source: "connector", ExternalID: "same-task", ObjectType: "issue"}}, collision.Mappings)

	// Moving the parent alone brings only one of the two mappings.
	move.Single = true
	moved, err := store.MoveIssueProject(ctx, move)
	require.NoError(t, err)
	require.Equal(t, target.ID, moved.Issue.ProjectID)
	mapping, err := store.ImportMappingBySource(ctx, target.ID, "connector", "issue", "same-task")
	require.NoError(t, err)
	require.Equal(t, parent.ID, *mapping.IssueID)
	return nil
}
