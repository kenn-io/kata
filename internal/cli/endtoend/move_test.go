package endtoend

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func setupMoveCLIProjects(t *testing.T) (*testenv.Env, string, db.Project, db.Project, db.Issue) {
	t.Helper()
	env, dir := realdaemon.SetupCLIEnv(t)
	ctx := t.Context()
	source, err := env.DB.CreateProject(ctx, "source-project")
	require.NoError(t, err)
	target, err := env.DB.CreateProject(ctx, "target-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID,
		Title:     "misfiled issue",
		Author:    "tester",
	})
	require.NoError(t, err)
	return env, dir, source, target, issue
}

func TestMoveCLI_RoundTrip(t *testing.T) {
	env, dir, source, target, issue := setupMoveCLIProjects(t)

	out := realdaemon.RunCLI(t, env, dir, "--project", source.Name, "move", issue.ShortID, target.Name)

	assert.Contains(t, out, source.Name+"#"+issue.ShortID)
	assert.Contains(t, out, target.Name+"#")
	stored, err := env.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, target.ID, stored.ProjectID)
	assert.NotEmpty(t, stored.ShortID)
}
