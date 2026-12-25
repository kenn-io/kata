package dbtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// checkExternalRootLocalPublishFrontier needs a clock and a comment change that
// only the tests of each store can provide, so it runs from there.
func checkExternalRootLocalPublishFrontier(t *testing.T, store db.Storage, backend Backend) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "external-root-local-frontier")
	require.NoError(t, err)
	inbound := time.Date(2026, 8, 20, 8, 0, 0, 0, time.UTC)
	localIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Local publish frontier", Author: "tester",
	})
	require.NoError(t, err)
	oldComment, _, err := store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: localIssue.ID, Author: "tester", Body: "Existing local comment",
	})
	require.NoError(t, err)
	require.NotNil(t, backend.InstallExternalRootClock)
	restoreClock := backend.InstallExternalRootClock(store, func() time.Time {
		return oldComment.CreatedAt
	})
	t.Cleanup(restoreClock)
	localBinding, _, err := store.CreateExternalRootBinding(ctx, db.CreateExternalRootBindingParams{
		ProjectID: project.ID, IssueID: localIssue.ID,
		ConnectorInstance: "notes", ExternalRootKey: "root-local-frontier",
		ExternalAccountKey: "opaque-account-key", Actor: "tester",
		ReceiveCommentsAfter: inbound, PublishComments: true, UseLocalPublishFrontier: true,
	})
	require.NoError(t, err)
	require.NotNil(t, localBinding.PublishCommentsAfter)
	assert.True(t, localBinding.PublishCommentsAfter.IsZero(),
		"local publish frontier is marker-governed and records the zero time")
	markers, err := store.ImportCommentMappingsByIssue(ctx, localIssue.ID)
	require.NoError(t, err)
	marked := false
	for _, mapping := range markers {
		if mapping.CommentID != nil && *mapping.CommentID == oldComment.ID &&
			mapping.Source == db.ExternalRootSkippedCommentMappingSource("notes") {
			marked = true
		}
	}
	assert.True(t, marked, "pre-binding local comment must carry a durable skip marker")

	// A comment committed after the binding must carry no skip marker even
	// when its timestamp does not exceed the pre-binding comment's, so it
	// stays eligible for outbound publication.
	require.NotNil(t, backend.BackdateCommentCreated)
	postBinding, _, err := store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: localIssue.ID, Author: "tester", Body: "Committed after binding",
	})
	require.NoError(t, err)
	require.NoError(t, backend.BackdateCommentCreated(ctx, store, postBinding.ID, oldComment.CreatedAt.Add(-time.Hour)))
	markers, err = store.ImportCommentMappingsByIssue(ctx, localIssue.ID)
	require.NoError(t, err)
	for _, mapping := range markers {
		if mapping.CommentID != nil && *mapping.CommentID == postBinding.ID {
			t.Fatalf("post-binding comment %d must not be marked skipped: %+v", postBinding.ID, mapping)
		}
	}
	return nil
}
