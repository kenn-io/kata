package endtoend

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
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

// A project alias wins over .kata.toml during resolve, so attaching over a
// different binding would get the file rewritten by the next command.
func TestProjectsAttachRefusesOtherBindingAndPrintsAWorkingSwitch(t *testing.T) {
	env := testenv.New(t)
	target, err := env.DB.CreateProject(t.Context(), "alpha")
	require.NoError(t, err)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://example.com/org/example-workspace.git")
	realdaemon.RunCLI(t, env, dir, "init", "--project", "beta")
	holder, err := env.DB.CreateProject(t.Context(), "gamma")
	require.NoError(t, err)
	alias, err := env.DB.AliasByIdentity(t.Context(), "example.com/org/example-workspace")
	require.NoError(t, err)
	require.NoError(t, env.DB.ReassignAlias(t.Context(), alias.ID, holder.ID))
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(sub, 0o750))
	// The subdirectory selects another daemon than the folder with the binding.
	parentDaemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the parent folder's daemon got %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(parentDaemon.Close)
	t.Setenv("KATA_SERVER", "")
	for folder, url := range map[string]string{dir: parentDaemon.URL, sub: env.URL} {
		require.NoError(t, os.WriteFile(filepath.Join(folder, ".kata.local.toml"),
			fmt.Appendf(nil, "version = 1\n[server]\nurl = %q\n", url), 0o600))
	}

	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "--workspace", sub, "projects", "attach", "alpha", "--reassign")

	refusal := clitest.RequireCLIError(t, err, cli.ExitConflict)
	assert.Equal(t, "project_binding_conflict", refusal.Code)
	assert.Contains(t, refusal.Message, `"gamma"`)
	alias, err = env.DB.AliasByIdentity(t.Context(), "example.com/org/example-workspace")
	require.NoError(t, err)
	assert.Equal(t, holder.ID, alias.ProjectID)
	bound, err := config.ReadProjectConfig(dir)
	require.NoError(t, err)
	assert.Equal(t, "beta", bound.Project.Name)

	command, ok := strings.CutPrefix(refusal.Hint, fmt.Sprintf("in %q, run: ", sub))
	require.True(t, ok, refusal.Hint)
	t.Chdir(sub)
	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), clitest.RetryShellArgs(t, command)...)
	require.NoError(t, err)
	bound, err = config.ReadProjectConfig(dir)
	require.NoError(t, err)
	assert.Equal(t, "alpha", bound.Project.Name)
	alias, err = env.DB.AliasByIdentity(t.Context(), "example.com/org/example-workspace")
	require.NoError(t, err)
	assert.Equal(t, target.ID, alias.ProjectID)
}
