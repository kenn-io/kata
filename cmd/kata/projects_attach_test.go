package main

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	runGit(t, dir, "init", "--quiet")
	runGit(t, dir, "remote", "add", "origin", "https://example.com/org/example-workspace.git")

	out := runCLI(t, env, dir, "--agent", "projects", "attach", "alpha")

	assert.Equal(t, "OK project action=attach project=alpha alias=example.com/org/example-workspace changed=true", out)
	alias, err := env.DB.AliasByIdentity(t.Context(), "example.com/org/example-workspace")
	require.NoError(t, err)
	assert.Equal(t, project.ID, alias.ProjectID)
	assert.Equal(t, []string{".git"}, dirEntries(t, dir))
}

// A project alias wins over .kata.toml during resolve, so attaching over a
// different binding would get the file rewritten by the next command.
func TestProjectsAttachRefusesOtherBindingAndPrintsTheSwitch(t *testing.T) {
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "alpha")
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(dir, "beta"))

	_, err = runCLICapture(t, env, dir, "projects", "attach", "alpha", "--reassign")

	refusal := requireCLIError(t, err, ExitConflict)
	assert.Equal(t, "project_binding_conflict", refusal.Code)
	command, ok := strings.CutPrefix(refusal.Hint, "run: ")
	require.True(t, ok, refusal.Hint)
	assert.Equal(t, []string{"init", "--replace", "--reassign", "--project", "alpha", "--workspace", dir}, retryShellArgs(t, command))
	_, err = env.DB.AliasByIdentity(t.Context(), "local://"+filepath.ToSlash(dir))
	assert.ErrorIs(t, err, db.ErrNotFound)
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
