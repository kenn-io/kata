package main

import (
	"bufio"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	internalclient "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func linkedCreateWorkspace(t *testing.T, name string) string {
	t.Helper()
	workspace := t.TempDir()
	if name != "" {
		require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = 1\n[project]\nname = '"+name+"'\n"), 0600))
		require.NoError(t, os.Mkdir(filepath.Join(workspace, ".git"), 0700))
		require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600))
		require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/example/repo.git\n"), 0600))
	}
	return workspace
}

func linkedCreateSession(t *testing.T, daemonURL string, args ...string) func(int, string, map[string]any) map[string]any {
	t.Helper()
	resetFlags(t)
	command := newRootCmd()
	in, input := io.Pipe()
	output, out := io.Pipe()
	command.SetIn(in)
	command.SetOut(out)
	command.SetErr(io.Discard)
	command.SetArgs(append([]string{"mcp", "serve"}, args...))
	if daemonURL != "" {
		command.SetContext(context.WithValue(t.Context(), internalclient.BaseURLKey{}, daemonURL))
	} else {
		command.SetContext(t.Context())
	}
	done := make(chan error, 1)
	go func() { done <- command.Execute(); _ = out.Close() }()
	t.Cleanup(func() { _ = input.Close(); _ = output.Close(); require.NoError(t, <-done) })
	send := mcpTestSender(t, input, bufio.NewReader(output))
	send(1, "server/discover", map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": currentMCPProtocolVersion, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}})
	return send
}

func linkedCreateCall(send func(int, string, map[string]any) map[string]any, id int, key string) map[string]any {
	return send(id, "tools/call", map[string]any{"name": "kata_create", "arguments": map[string]any{"title": "Example task " + key, "idempotency_key": key}})
}

func TestMCPLinkedCreateRealDaemon(t *testing.T) {
	for _, scope := range [][]string{{"--all"}, {"--projects", "example-project"}} {
		t.Run(scope[0], func(t *testing.T) {
			setupKataEnv(t)
			env := testenv.New(t)
			project, err := env.DB.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			t.Chdir(linkedCreateWorkspace(t, project.Name))
			send := linkedCreateSession(t, env.URL, scope...)
			result := linkedCreateCall(send, 2, "first")
			require.NotEqual(t, true, result["isError"], "%v", result)
			require.Equal(t, project.Name, result["structuredContent"].(map[string]any)["project"].(map[string]any)["name"])
			issues, err := env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: project.ID})
			require.NoError(t, err)
			require.Len(t, issues, 1)
		})
	}
}

func TestMCPUnlinkedCreateRequiresProject(t *testing.T) {
	setupKataEnv(t)
	env := testenv.New(t)
	t.Chdir(linkedCreateWorkspace(t, ""))
	result := linkedCreateCall(linkedCreateSession(t, env.URL, "--all"), 2, "unlinked")
	require.Equal(t, true, result["isError"], "%v", result)
	require.Contains(t, result, "content")
	require.Contains(t, result["content"], map[string]any{"type": "text", "text": "multi-project operations require project: no .kata.toml ancestor and no git ancestor"})
}

func TestMCPExcludedProjectDoesNotChangeLink(t *testing.T) {
	setupKataEnv(t)
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "allowed-project")
	require.NoError(t, err)
	_, err = env.DB.CreateProject(t.Context(), "excluded-project")
	require.NoError(t, err)
	workspace := linkedCreateWorkspace(t, "excluded-project")
	before, err := os.ReadFile(filepath.Join(workspace, ".kata.toml")) //nolint:gosec // G304: fixture file is created by the test under TempDir.
	require.NoError(t, err)
	t.Chdir(workspace)
	result := linkedCreateCall(linkedCreateSession(t, env.URL, "--projects", "allowed-project"), 2, "excluded")
	require.Equal(t, true, result["isError"], "%v", result)
	_, err = env.DB.AliasByIdentity(t.Context(), "github.com/example/repo")
	require.ErrorIs(t, err, db.ErrNotFound)
	after, err := os.ReadFile(filepath.Join(workspace, ".kata.toml")) //nolint:gosec // G304: fixture file is created by the test under TempDir.
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestMCPCreateAfterRenameAndNameReuse(t *testing.T) {
	setupKataEnv(t)
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	t.Chdir(linkedCreateWorkspace(t, project.Name))
	send := linkedCreateSession(t, env.URL, "--all")
	result := linkedCreateCall(send, 2, "before-rename")
	require.NotEqual(t, true, result["isError"], "%v", result)
	_, err = env.DB.RenameProject(t.Context(), project.ID, "renamed-project")
	require.NoError(t, err)
	other, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	result = linkedCreateCall(send, 3, "after-rename")
	require.NotEqual(t, true, result["isError"], "%v", result)
	require.Equal(t, "renamed-project", result["structuredContent"].(map[string]any)["project"].(map[string]any)["name"])
	issues, err := env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: project.ID})
	require.NoError(t, err)
	require.Len(t, issues, 2)
	issues, err = env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: other.ID})
	require.NoError(t, err)
	require.Empty(t, issues)
}

func TestMCPAllowlistCreateAfterWorkspaceRepair(t *testing.T) {
	setupKataEnv(t)
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	workspace := linkedCreateWorkspace(t, project.Name)
	t.Chdir(workspace)
	send := linkedCreateSession(t, env.URL, "--projects", project.Name)
	require.NotEqual(t, true, linkedCreateCall(send, 2, "before")["isError"])
	_, err = env.DB.RenameProject(t.Context(), project.ID, "renamed-project")
	require.NoError(t, err)
	_, _, err = resolveProjectIDAndName(t.Context(), env.URL, workspace)
	require.NoError(t, err)
	result := linkedCreateCall(send, 3, "after")
	require.NotEqual(t, true, result["isError"], "%v", result)
	require.Equal(t, "renamed-project", result["structuredContent"].(map[string]any)["project"].(map[string]any)["name"])
}

func TestMCPAllowlistDiscoveryAfterNameReuse(t *testing.T) {
	setupKataEnv(t)
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	t.Chdir(linkedCreateWorkspace(t, project.Name))
	send := linkedCreateSession(t, env.URL, "--projects", project.Name)
	_, err = env.DB.RenameProject(t.Context(), project.ID, "renamed-project")
	require.NoError(t, err)
	_, err = env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	send(2, "tools/list", map[string]any{})
	_, err = env.DB.AliasByIdentity(t.Context(), "github.com/example/repo")
	require.ErrorIs(t, err, db.ErrNotFound)
}

func TestMCPAllowlistCreateAfterRenameBeforeSession(t *testing.T) {
	setupKataEnv(t)
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	workspace := linkedCreateWorkspace(t, project.Name)
	t.Chdir(workspace)
	_, _, err = resolveProjectIDAndName(t.Context(), env.URL, workspace)
	require.NoError(t, err)
	_, err = env.DB.RenameProject(t.Context(), project.ID, "renamed-project")
	require.NoError(t, err)
	result := linkedCreateCall(linkedCreateSession(t, env.URL, "--projects", "renamed-project"), 2, "renamed")
	require.NotEqual(t, true, result["isError"], "%v", result)
	require.Equal(t, "renamed-project", result["structuredContent"].(map[string]any)["project"].(map[string]any)["name"])
}

func TestMCPDiscoveryDoesNotRepairExcludedProject(t *testing.T) {
	setupKataEnv(t)
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "allowed-project")
	require.NoError(t, err)
	_, err = env.DB.CreateProject(t.Context(), "excluded-project")
	require.NoError(t, err)
	workspace := linkedCreateWorkspace(t, "excluded-project")
	t.Chdir(workspace)
	_, _, err = resolveProjectIDAndName(t.Context(), env.URL, workspace)
	require.NoError(t, err)
	path := filepath.Join(workspace, ".kata.toml")
	before := []byte("version = 1\n[project]\nname = 'allowed-project'\n")
	require.NoError(t, os.WriteFile(path, before, 0600))
	send := linkedCreateSession(t, env.URL, "--projects", "allowed-project")
	send(2, "tools/list", map[string]any{})
	after, err := os.ReadFile(path) //nolint:gosec // G304: fixture file is created by the test under TempDir.
	require.NoError(t, err)
	require.Equal(t, before, after)
	result := linkedCreateCall(send, 3, "excluded-alias")
	require.Equal(t, true, result["isError"], "%v", result)
}

func TestMCPCreateDoesNotSendPathToRemoteDaemon(t *testing.T) {
	setupKataEnv(t)
	env := testenv.New(t, testenv.WithAuthToken("fixture-token"))
	_, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	workspace := linkedCreateWorkspace(t, "example-project")
	t.Chdir(workspace)
	server, recorder := projectResolutionProxy(t, env, "")
	selectProjectResolutionRemote(t, env, workspace, server.URL, "environment")
	result := linkedCreateCall(linkedCreateSession(t, "", "--all"), 2, "remote")
	require.NotEqual(t, true, result["isError"], "%v", result)
	requests := recorder.take()
	require.NotEmpty(t, requests)
	for _, request := range requests {
		require.NotContains(t, request.body, "start_path")
	}
}
