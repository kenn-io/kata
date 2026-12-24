package mcpcmd

import (
	"bufio"
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	internalclient "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
	mcpserver "go.kenn.io/kata/internal/mcp"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func linkedCreateWorkspace(t *testing.T, name string) string {
	t.Helper()
	if name == "" {
		return t.TempDir()
	}
	workspace := testfix.InitGitRepo(t)
	testfix.WriteKataToml(t, workspace, name)
	testfix.RunGit(t, workspace, "remote", "add", "origin", "https://github.com/example/repo.git")
	return workspace
}

func TestMCPAllowlistRenamedProjectDoesNotLinkReplacement(t *testing.T) {
	clitest.SetupKataEnv(t)
	clitest.ResetFlags(t)
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	t.Chdir(linkedCreateWorkspace(t, project.Name))
	scope, err := mcpserver.NewAllowlistScope([]mcpserver.ProjectIdentity{{ID: project.ID, UID: project.UID, Name: project.Name}})
	require.NoError(t, err)
	_, err = env.DB.RenameProject(t.Context(), project.ID, "renamed-project")
	require.NoError(t, err)
	_, err = env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	hook := mcpCreateProjectHook(scope, "", cli.DaemonAPI{Client: env.HTTP, BaseURL: env.URL})
	require.NotNil(t, hook)
	_, resolveErr := hook(t.Context())
	_, err = env.DB.AliasByIdentity(t.Context(), "github.com/example/repo")
	require.ErrorIs(t, err, db.ErrNotFound)
	_ = clitest.RequireCLIError(t, resolveErr, cli.ExitNotFound)
}

func linkedCreateSession(t *testing.T, daemonURL string, args ...string) func(int, string, map[string]any) map[string]any {
	t.Helper()
	clitest.ResetFlags(t)
	command := clitest.NewRootCmd()
	in, input := io.Pipe()
	output, out := io.Pipe()
	command.SetIn(in)
	command.SetOut(out)
	command.SetErr(io.Discard)
	command.SetArgs(append([]string{"mcp", "serve"}, args...))
	command.SetContext(context.WithValue(t.Context(), internalclient.BaseURLKey{}, daemonURL))
	done := make(chan error, 1)
	go func() { done <- command.Execute(); _ = out.Close() }()
	t.Cleanup(func() { _ = input.Close(); _ = output.Close(); require.NoError(t, <-done) })
	send := mcpTestSender(t, input, bufio.NewReader(output))
	send(1, "server/discover", map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": clitest.CurrentMCPProtocolVersion, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}})
	return send
}

func linkedCreateCall(send func(int, string, map[string]any) map[string]any, id int, key string) map[string]any {
	return send(id, "tools/call", map[string]any{"name": "kata_create", "arguments": map[string]any{"title": "Example task " + key, "idempotency_key": key}})
}

func TestMCPLinkedCreateRealDaemon(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope []string
	}{
		{"all projects", []string{"--all"}},
		{"allowlist in freshly linked workspace", []string{"--projects", "example-project"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.SetupKataEnv(t)
			env := testenv.New(t)
			project, err := env.DB.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			workspace := linkedCreateWorkspace(t, project.Name)
			t.Chdir(workspace)
			send := linkedCreateSession(t, env.URL, tc.scope...)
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
	clitest.SetupKataEnv(t)
	env := testenv.New(t)
	workspace := linkedCreateWorkspace(t, "")
	t.Chdir(workspace)
	server, recorder := realdaemon.ProjectResolutionProxy(t, env, "")
	result := linkedCreateCall(linkedCreateSession(t, server.URL, "--all"), 2, "unlinked")
	require.Equal(t, true, result["isError"], "%v", result)
	require.Contains(t, result["content"], map[string]any{"type": "text", "text": "multi-project operations require project: no .kata.toml ancestor and no git ancestor"})
	for _, request := range recorder.Take() {
		require.NotContains(t, request.Body, "start_path")
	}
}
