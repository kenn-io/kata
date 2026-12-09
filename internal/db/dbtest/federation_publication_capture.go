package dbtest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federationpublication"
)

// RunFederationPublicationNativeCapture exercises native comment history and
// collision checks against both destination implementations.
func RunFederationPublicationNativeCapture(t *testing.T, target db.Storage, backend Backend) {
	t.Helper()
	source := backend.Open(t)
	t.Cleanup(func() { _ = source.Close() })
	ctx := t.Context()
	project, _, err := source.CreateProjectAndEvent(ctx, "capture-source", "writer")
	require.NoError(t, err)
	issue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Source issue", Author: "writer"})
	require.NoError(t, err)
	_, _, err = source.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "writer", Body: "Discussion"})
	require.NoError(t, err)
	document, err := federationpublication.Capture(ctx, source, project.ID, db.FederationPublication{OperationUID: "01K00000000000000000000005", SourceInstanceUID: source.InstanceUID(), ProjectUID: project.UID, TargetInstanceUID: target.InstanceUID(), ProjectName: project.Name})
	require.NoError(t, err)
	require.NoError(t, target.(db.FederationPublicationStore).CheckFederationPublicationCollisions(ctx, document))
	require.ErrorIs(t, source.(db.FederationPublicationStore).CheckFederationPublicationCollisions(ctx, document), db.ErrFederationPublicationConflict)
}
