package cli

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestBareWorkspaceRefLookupInArchivedProject(t *testing.T) {
	testenv.NewServer = daemon.NewServer
	env := testenv.New(t)
	dir := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(dir, "old-project"))
	project, err := env.DB.CreateProject(t.Context(), "old-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Original", Author: "user-a"})
	require.NoError(t, err)
	_, _, err = env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: project.ID, Actor: "tester", Force: true})
	require.NoError(t, err)
	cmd := &cobra.Command{Use: "unbind"}
	cmd.SetContext(t.Context())

	got, _, err := lookupIssueRef(cmd, DaemonAPI{Ctx: t.Context(), Client: env.HTTP, BaseURL: env.URL}, dir, issue.ShortID, true)

	require.NoError(t, err)
	assert.Equal(t, project.ID, got)
}
