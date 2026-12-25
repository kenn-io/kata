package projectcmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestScopedTokenBareRefAfterRename(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(dir, "old-project"))
	project, err := env.DB.CreateProject(t.Context(), "old-project")
	require.NoError(t, err)
	_, err = env.DB.AttachAlias(t.Context(), project.ID, "local://"+dir, "local")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Original", Author: "user-a"})
	require.NoError(t, err)
	_, err = env.DB.RenameProject(t.Context(), project.ID, "current-project")
	require.NoError(t, err)
	_, err = env.DB.CreateProject(t.Context(), "old-project")
	require.NoError(t, err)

	clitest.ResetFlags(t)
	got, _, err := lookupScopedTokenIssue(cli.DaemonAPI{Ctx: t.Context(), Client: env.HTTP, BaseURL: env.URL}, dir, issue.ShortID)

	require.NoError(t, err)
	assert.Equal(t, project.ID, got)
}
