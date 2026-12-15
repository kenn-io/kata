package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	internalclient "go.kenn.io/kata/internal/client"
)

func TestMCPAllCreatesInLinkedRepository(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	workspace := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = 1\n[project]\nname = 'spoke-project'\n"), 0600))
	t.Chdir(workspace)
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveMCPTestHealth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects/resolve":
			_, _ = io.WriteString(w, `{"project":{"id":42,"name":"spoke-project"}}`)
		case "/api/v1/projects":
			_, _ = io.WriteString(w, `{"projects":[{"id":42,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","name":"spoke-project","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"}]}`)
		case "/api/v1/projects/42/issues":
			_, _ = io.WriteString(w, `{"changed":true,"issue":{"id":1,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV","project_id":42,"project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","short_id":"abc1","title":"fix the login bug","status":"open","author":"example-agent","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z","updated_at":"2026-08-11T00:00:00Z"},"event":{"id":9,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAW","type":"issue.created","actor":"example-agent","content_hash":"hash","created_at":"2026-08-11T00:00:00Z","origin_instance_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAX","payload":"{}","project_id":42,"project_name":"spoke-project","project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(daemon.Close)
	command := newRootCmd()
	in, input := io.Pipe()
	output, out := io.Pipe()
	command.SetIn(in)
	command.SetOut(out)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"mcp", "serve", "--all"})
	command.SetContext(context.WithValue(t.Context(), internalclient.BaseURLKey{}, daemon.URL))
	done := make(chan error, 1)
	go func() { done <- command.Execute(); _ = out.Close() }()
	t.Cleanup(func() { _ = input.Close(); _ = output.Close(); <-done })
	reader := bufio.NewReader(output)
	send := func(id int, method string, params map[string]any) map[string]any {
		t.Helper()
		b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		require.NoError(t, err)
		_, err = input.Write(append(b, '\n'))
		require.NoError(t, err)
		line, err := reader.ReadBytes('\n')
		require.NoError(t, err)
		var response map[string]any
		require.NoError(t, json.Unmarshal(line, &response))
		require.NotContains(t, response, "error")
		return response["result"].(map[string]any)
	}
	send(1, "server/discover", map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": currentMCPProtocolVersion, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}})
	result := send(2, "tools/call", map[string]any{"name": "kata_create", "arguments": map[string]any{"title": "fix the login bug", "idempotency_key": "login-bug"}})
	require.NotEqual(t, true, result["isError"], "%v", result)
	require.Equal(t, "spoke-project", result["structuredContent"].(map[string]any)["project"].(map[string]any)["name"])
}
