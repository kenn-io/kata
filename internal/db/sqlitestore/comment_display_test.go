package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/uid"
)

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
