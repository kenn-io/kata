package realdaemon

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// HistoricalOutputFixture creates an issue that once lived in another project,
// to test output that names its old reference.
func HistoricalOutputFixture(t *testing.T, options ...testenv.Option) (*testenv.Env, string, db.Project, db.Issue, string) {
	t.Helper()
	return HistoricalOutputFixtureWithTarget(t, "target-project", options...)
}

// HistoricalOutputFixtureWithTarget is HistoricalOutputFixture with a chosen
// target project name.
func HistoricalOutputFixtureWithTarget(t *testing.T, targetName string, options ...testenv.Option) (*testenv.Env, string, db.Project, db.Issue, string) {
	t.Helper()
	env := testenv.New(t, options...)
	dir, sourceID := InitLocalBoundWorkspace(t, env, "source-project")
	target, err := env.DB.CreateProject(t.Context(), targetName)
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: sourceID, UID: "01HZNQ7VFPK1XGD8R5MABCD4EX", Title: "Moved task", Author: "worker"})
	require.NoError(t, err)
	_, _, err = env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: target.ID, UID: "01HZNQ7VFPK1XGD8R5MABXD4EX", Title: "Destination collision", Author: "worker"})
	require.NoError(t, err)
	moved, err := env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: sourceID, ToProjectID: target.ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)
	unrelated, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: sourceID, UID: "11HZNQ7VFPK1XGD8R5MABCD4EX", Title: "Unrelated source task", Author: "worker"})
	require.NoError(t, err)
	require.Equal(t, moved.Issue.ShortID, unrelated.ShortID, "a bare current short ID addresses another issue in this workspace")
	return env, dir, target, moved.Issue, issue.ShortID
}
