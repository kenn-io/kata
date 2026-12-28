package endtoend

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.Name()
	}
	return names
}

func TestProjectsAttachAttachesWorkspaceAliasWithoutWritingFiles(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "alpha")
	require.NoError(t, err)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://example.com/org/example-workspace.git")

	out := realdaemon.RunCLI(t, env, dir, "--agent", "projects", "attach", "alpha")

	assert.Equal(t, "OK project action=attach project=alpha alias=example.com/org/example-workspace changed=true", out)
	alias, err := env.DB.AliasByIdentity(t.Context(), "example.com/org/example-workspace")
	require.NoError(t, err)
	assert.Equal(t, project.ID, alias.ProjectID)
	assert.Equal(t, []string{".git"}, dirEntries(t, dir))
}

// An attached alias is enough for a bare issue ref, in a read and in a write.
func TestBareRefsUseTheAttachedAlias(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "alpha")
	require.NoError(t, err)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://example.com/org/example-workspace.git")
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "attached task", Author: "tester"})
	require.NoError(t, err)

	_, err = realdaemon.RunCLICapture(t, env, dir, "show", issue.ShortID)
	before := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Equal(t, "no project bound to this workspace; use a qualified ref (e.g. kata#abc4)", before.Message)
	_, err = realdaemon.RunCLICapture(t, env, dir, "comment", issue.ShortID, "-m", "too early")
	assert.Equal(t, before.Message, clitest.RequireCLIError(t, err, cli.ExitValidation).Message)

	// A remote Kata can't turn into an alias must not hide the advice either.
	odd := t.TempDir()
	clitest.RunGit(t, odd, "init", "--quiet")
	clitest.RunGit(t, odd, "remote", "add", "origin", "/srv/git/example.git")
	_, err = realdaemon.RunCLICapture(t, env, odd, "show", issue.ShortID)
	assert.Equal(t, before.Message, clitest.RequireCLIError(t, err, cli.ExitValidation).Message)

	realdaemon.RunCLI(t, env, dir, "projects", "attach", "alpha")

	assert.Contains(t, realdaemon.RunCLI(t, env, dir, "show", issue.ShortID), "attached task")
	assert.Contains(t, realdaemon.RunCLI(t, env, dir, "show", issue.UID), "attached task")
	realdaemon.RunCLI(t, env, dir, "comment", issue.ShortID, "-m", "through the alias")
	comments, err := env.DB.CommentsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Equal(t, "through the alias", comments[0].Body)
	assert.Equal(t, []string{".git"}, dirEntries(t, dir))
}

// A project alias wins over .kata.toml during resolve, so attaching over a
// different binding would get the file rewritten by the next command.
func TestProjectsAttachRefusesOtherBindingOfTheEnclosingFolder(t *testing.T) {
	env := testenv.New(t)
	target, err := env.DB.CreateProject(t.Context(), "alpha")
	require.NoError(t, err)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://example.com/org/example-workspace.git")
	realdaemon.RunCLI(t, env, dir, "init", "--project", "beta")
	before, err := env.DB.AliasByIdentity(t.Context(), "example.com/org/example-workspace")
	require.NoError(t, err)
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(sub, 0o750))

	_, err = realdaemon.RunCLICapture(t, env, sub, "projects", "attach", "alpha", "--reassign")

	refusal := clitest.RequireCLIError(t, err, cli.ExitConflict)
	assert.Equal(t, "project_binding_conflict", refusal.Code)
	assert.Contains(t, refusal.Message, strconv.Quote(filepath.Join(dir, ".kata.toml")))
	assert.Contains(t, refusal.Message, `"beta"`)
	after, err := env.DB.AliasByIdentity(t.Context(), "example.com/org/example-workspace")
	require.NoError(t, err)
	assert.Equal(t, before, after)
	bound, err := config.ReadProjectConfig(dir)
	require.NoError(t, err)
	assert.Equal(t, "beta", bound.Project.Name)

	// The hint: change the name in that file, then repeat the same command.
	assert.Contains(t, refusal.Hint, "project name in that file")
	require.NoError(t, config.ReplaceProjectConfig(filepath.Join(dir, ".kata.toml"), "alpha"))
	realdaemon.RunCLI(t, env, sub, "projects", "attach", "alpha", "--reassign")
	moved, err := env.DB.AliasByIdentity(t.Context(), "example.com/org/example-workspace")
	require.NoError(t, err)
	assert.Equal(t, target.ID, moved.ProjectID)
}
