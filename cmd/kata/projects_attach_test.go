package main

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	runGit(t, dir, "init", "--quiet")
	runGit(t, dir, "remote", "add", "origin", "https://example.com/org/example-workspace.git")

	out := runCLI(t, env, dir, "--agent", "projects", "attach", "alpha")

	assert.Equal(t, "OK project action=attach project=alpha alias=example.com/org/example-workspace changed=true", out)
	alias, err := env.DB.AliasByIdentity(t.Context(), "example.com/org/example-workspace")
	require.NoError(t, err)
	assert.Equal(t, project.ID, alias.ProjectID)
	assert.Equal(t, []string{".git"}, dirEntries(t, dir))
}

// The alias of the other project ends in the name asked for, so only the exact
// project name tells the two apart.
func TestProjectsAttachMovesAliasToTheExactlyNamedProject(t *testing.T) {
	env := testenv.New(t)
	named, err := env.DB.CreateProject(t.Context(), "api")
	require.NoError(t, err)
	holder, err := env.DB.CreateProject(t.Context(), "org-api")
	require.NoError(t, err)
	_, err = env.DB.AttachAlias(t.Context(), holder.ID, "example.com/org/api", "git")
	require.NoError(t, err)
	dir := t.TempDir()
	runGit(t, dir, "init", "--quiet")
	runGit(t, dir, "remote", "add", "origin", "https://example.com/org/api.git")
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(sub, 0o750))

	out := runCLI(t, env, sub, "--agent", "projects", "attach", "api", "--reassign")

	assert.Equal(t, "OK project action=attach project=api alias=example.com/org/api changed=true", out)
	alias, err := env.DB.AliasByIdentity(t.Context(), "example.com/org/api")
	require.NoError(t, err)
	assert.Equal(t, named.ID, alias.ProjectID)
}

// Other project commands match an alias by its last part. Attach must not: it
// would bind the workspace to a project nobody named.
func TestProjectsAttachRefusesNameThatOnlyMatchesAnAlias(t *testing.T) {
	env := testenv.New(t)
	holder, err := env.DB.CreateProject(t.Context(), "org-api")
	require.NoError(t, err)
	_, err = env.DB.AttachAlias(t.Context(), holder.ID, "example.com/org/api", "git")
	require.NoError(t, err)

	_, err = runCLICapture(t, env, t.TempDir(), "projects", "attach", "api")

	assert.Contains(t, requireCLIError(t, err, ExitNotFound).Message, `"api"`)
}

func TestProjectsAttachReportsNameThatIsAnotherProjectsID(t *testing.T) {
	env := testenv.New(t)
	first, err := env.DB.CreateProject(t.Context(), "alpha")
	require.NoError(t, err)
	name := strconv.FormatInt(first.ID, 10)
	_, err = env.DB.CreateProject(t.Context(), name)
	require.NoError(t, err)

	_, err = runCLICapture(t, env, t.TempDir(), "projects", "attach", name)

	assert.Contains(t, requireCLIError(t, err, ExitValidation).Message, "ambiguous")
}

// A project alias wins over .kata.toml during resolve, so attaching over a
// different binding would get the file rewritten by the next command.
func TestProjectsAttachRefusesOtherBindingAndPrintsAWorkingSwitch(t *testing.T) {
	env := testenv.New(t)
	target, err := env.DB.CreateProject(t.Context(), "alpha")
	require.NoError(t, err)
	dir := t.TempDir()
	runGit(t, dir, "init", "--quiet")
	runGit(t, dir, "remote", "add", "origin", "https://example.com/org/example-workspace.git")
	runCLI(t, env, dir, "init", "--project", "beta")
	holder, err := env.DB.CreateProject(t.Context(), "gamma")
	require.NoError(t, err)
	alias, err := env.DB.AliasByIdentity(t.Context(), "example.com/org/example-workspace")
	require.NoError(t, err)
	require.NoError(t, env.DB.ReassignAlias(t.Context(), alias.ID, holder.ID))
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(sub, 0o750))

	_, err = runCLICapture(t, env, sub, "projects", "attach", "alpha", "--reassign")

	refusal := requireCLIError(t, err, ExitConflict)
	assert.Equal(t, "project_binding_conflict", refusal.Code)
	assert.Contains(t, refusal.Message, `"gamma"`)
	alias, err = env.DB.AliasByIdentity(t.Context(), "example.com/org/example-workspace")
	require.NoError(t, err)
	assert.Equal(t, holder.ID, alias.ProjectID)
	bound, err := config.ReadProjectConfig(dir)
	require.NoError(t, err)
	assert.Equal(t, "beta", bound.Project.Name)

	command, ok := strings.CutPrefix(refusal.Hint, "run: ")
	require.True(t, ok, refusal.Hint)
	_, _, err = executeRootCapture(t, contextWithBaseURL(t.Context(), env.URL), retryShellArgs(t, command)...)
	require.NoError(t, err)
	bound, err = config.ReadProjectConfig(dir)
	require.NoError(t, err)
	assert.Equal(t, "alpha", bound.Project.Name)
	alias, err = env.DB.AliasByIdentity(t.Context(), "example.com/org/example-workspace")
	require.NoError(t, err)
	assert.Equal(t, target.ID, alias.ProjectID)
}

// A fresh clone: the file is there, and no command has attached the alias yet.
func TestProjectsAttachRefusesOtherBindingBeforeAnyAlias(t *testing.T) {
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "alpha")
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(dir, "beta"))

	_, err = runCLICapture(t, env, dir, "projects", "attach", "alpha")

	refusal := requireCLIError(t, err, ExitConflict)
	assert.Equal(t, "project_binding_conflict", refusal.Code)
	assert.NotContains(t, refusal.Hint, "--reassign")
}

// The file still has the old name of the project that holds the alias.
func TestProjectsAttachRepeatsAfterAProjectRename(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	runGit(t, dir, "init", "--quiet")
	runGit(t, dir, "remote", "add", "origin", "https://example.com/org/example-workspace.git")
	runCLI(t, env, dir, "init", "--project", "old-name")
	runCLI(t, env, t.TempDir(), "projects", "rename", "old-name", "new-name")

	out := runCLI(t, env, dir, "--agent", "projects", "attach", "new-name")

	assert.Equal(t, "OK project action=attach project=new-name alias=example.com/org/example-workspace changed=false", out)
}

func TestProjectsAttachRejectsOlderDaemonBeforeWriting(t *testing.T) {
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/health":
			_ = json.MarshalWrite(w, map[string]any{"ok": true, "api_schema_version": "0.152.0"})
		case r.Method != http.MethodGet:
			writes.Add(1)
			http.NotFound(w, r)
		default:
			_, _ = w.Write([]byte(`{"projects":[{"id":1,"name":"alpha","aliases":[]}]}`))
		}
	}))
	t.Cleanup(server.Close)

	_, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL),
		"--workspace", t.TempDir(), "projects", "attach", "alpha")

	refusal := requireCLIError(t, err, ExitValidation)
	assert.Equal(t, "daemon_api_too_old", refusal.Code)
	assert.Zero(t, writes.Load())
}
