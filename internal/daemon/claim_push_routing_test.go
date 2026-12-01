package daemon_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// A creation in the destination stream may precede a later return move.
func TestClaimPushRoutingCreatedThenMovedBack(t *testing.T) {
	env := testenv.New(t)
	a, err := env.DB.CreateProject(t.Context(), "project-a")
	require.NoError(t, err)
	b, err := env.DB.CreateProject(t.Context(), "project-b")
	require.NoError(t, err)
	for _, project := range []db.Project{a, b} {
		_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:7777", HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "tester"})
		require.NoError(t, err)
	}
	issue, created, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: a.ID, Title: "Target", Author: "tester"})
	require.NoError(t, err)
	moved, err := env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: a.ID, ToProjectID: b.ID, IfMatchRev: issue.Revision, Actor: "tester"})
	require.NoError(t, err)
	_, err = env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: b.ID, ToProjectID: a.ID, IfMatchRev: moved.Issue.Revision, Actor: "tester"})
	require.NoError(t, err)
	events, err := env.DB.PendingFederationPushEvents(t.Context(), a.ID, env.DB.InstanceUID(), 0, 1000)
	require.NoError(t, err)
	var matching []db.Event
	for _, event := range events {
		if event.IssueUID != nil && *event.IssueUID == issue.UID && (event.Type == "issue.created" || event.Type == "issue.moved") {
			matching = append(matching, event)
		}
	}
	require.Len(t, matching, 2)
	require.Equal(t, created.ID, matching[0].ID)
	require.Equal(t, "issue.moved", matching[1].Type)
}
