package dbtest

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkHeaderSnapshotCommentDisplay(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 42, HubProjectUID: project.UID, Enabled: true,
	})
	require.NoError(t, err)

	const issueUID = "01CCCCCCCCCCCCCCCCCCCCCCCC"
	const writerCommentUID = "01AAAAAAAAAAAAAAAAAAAAAAAA"
	const suppressedCommentUID = "01BBBBBBBBBBBBBBBBBBBBBBBB"
	payload := jsontext.Value(`{"uid":"` + issueUID + `","short_id":"cccc","title":"Task","body":"","author":"worker","status":"open","metadata":{},"created_at":"2026-10-07T11:00:00Z","comments":[{"comment_uid":"` + writerCommentUID + `","author":"worker","body":"Visible contribution","created_at":"2026-10-07T11:01:00Z","teammate":"route","attributed_teammate":"writer"},{"comment_uid":"` + suppressedCommentUID + `","author":"worker","body":"Explicitly suppressed contribution","created_at":"2026-10-07T11:02:00Z","teammate":"route","attributed_teammate":""}]}`)
	issueUIDValue := issueUID
	snapshot := newRemoteEvent(t, project, &issueUIDValue, "issue.snapshot", "worker", "01DDDDDDDDDDDDDDDDDDDDDDDD", time.Now().UnixMilli(), payload)
	_, err = store.InsertRemoteEvent(ctx, project.ID, snapshot)
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))

	issue, err := store.IssueByUID(ctx, issueUID, db.IncludeDeletedYes)
	require.NoError(t, err)
	comments, err := store.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	byUID := make(map[string]db.Comment, len(comments))
	for _, comment := range comments {
		byUID[comment.UID] = comment
	}
	visible := byUID[writerCommentUID]
	require.NotZero(t, visible.ID)
	require.NotNil(t, visible.AttributedTeammate)
	require.Equal(t, "writer", *visible.AttributedTeammate)
	require.Equal(t, "route", visible.Teammate)
	suppressed := byUID[suppressedCommentUID]
	require.NotZero(t, suppressed.ID)
	require.NotNil(t, suppressed.AttributedTeammate)
	require.Empty(t, *suppressed.AttributedTeammate)
	require.Equal(t, "route", suppressed.Teammate)
	return nil
}
