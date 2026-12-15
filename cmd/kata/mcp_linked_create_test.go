package main

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	internalclient "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
	mcpserver "go.kenn.io/kata/internal/mcp"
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

func TestMCPAllowlistRenameDuringResolutionDoesNotLinkExcludedProject(t *testing.T) {
	setupKataEnv(t)
	resetFlags(t)
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	t.Chdir(linkedCreateWorkspace(t, project.Name))
	scope, err := mcpserver.NewAllowlistScope([]mcpserver.ProjectIdentity{{ID: project.ID, UID: project.UID, Name: project.Name}})
	require.NoError(t, err)
	transport := env.HTTP.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	httpClient := *env.HTTP
	httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/api/v1/projects/resolve" {
			if _, err := env.DB.RenameProject(req.Context(), project.ID, "renamed-project"); err != nil {
				return nil, err
			}
			if _, err := env.DB.CreateProject(req.Context(), "example-project"); err != nil {
				return nil, err
			}
		}
		return transport.RoundTrip(req)
	})
	hook := mcpCreateProjectHook(scope, "", daemonAPI{client: &httpClient, baseURL: env.URL})
	require.NotNil(t, hook)
	_, resolveErr := hook(t.Context())
	_, err = env.DB.AliasByIdentity(t.Context(), "github.com/example/repo")
	require.ErrorIs(t, err, db.ErrNotFound)
	ce := requireCLIError(t, resolveErr, ExitNotFound)
	require.Equal(t, "not_found", ce.Code)
	require.Equal(t, "resource not found", ce.Message)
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
	for _, tc := range []struct {
		name  string
		scope []string
	}{
		{"all projects", []string{"--all"}},
		{"allowlist in freshly linked workspace", []string{"--projects", "example-project"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupKataEnv(t)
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
	setupKataEnv(t)
	env := testenv.New(t)
	workspace := linkedCreateWorkspace(t, "")
	t.Chdir(workspace)
	server, recorder := projectResolutionProxy(t, env, "")
	result := linkedCreateCall(linkedCreateSession(t, server.URL, "--all"), 2, "unlinked")
	require.Equal(t, true, result["isError"], "%v", result)
	require.Contains(t, result, "content")
	require.Contains(t, result["content"], map[string]any{"type": "text", "text": "multi-project operations require project: no .kata.toml ancestor and no git ancestor"})
	for _, request := range recorder.take() {
		require.NotContains(t, request.body, "start_path")
	}
}
