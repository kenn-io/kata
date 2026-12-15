package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	internalclient "go.kenn.io/kata/internal/client"
)

func TestMCPExcludedLinkedProjectCreateLeavesAliasUntouched(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	workspace := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = 1\n[project]\nname = 'excluded-project'\n"), 0600))
	require.NoError(t, os.Mkdir(filepath.Join(workspace, ".git"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/example/repo.git\n"), 0600))
	t.Chdir(workspace)
	var alias string
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveMCPTestHealth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects":
			_, _ = io.WriteString(w, `{"projects":[{"id":42,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","name":"allowed-project","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"},{"id":43,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAB","name":"excluded-project","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"}]}`)
		case "/api/v1/projects/resolve":
			var body struct {
				Name  string `json:"name"`
				Alias struct {
					Identity string `json:"identity"`
				} `json:"alias"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Alias.Identity != "" && body.Name == "" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"code":"project_not_initialized","message":"alias not registered"}}`)
				return
			}
			if body.Name != "" {
				alias = body.Alias.Identity
			}
			_, _ = io.WriteString(w, `{"project":{"id":43,"name":"excluded-project"}}`)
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
	command.SetArgs([]string{"mcp", "serve", "--projects", "allowed-project"})
	command.SetContext(context.WithValue(t.Context(), internalclient.BaseURLKey{}, daemon.URL))
	done := make(chan error, 1)
	go func() { done <- command.Execute(); _ = out.Close() }()
	t.Cleanup(func() { _ = input.Close(); _ = output.Close(); <-done })
	send := mcpTestSender(t, input, bufio.NewReader(output))
	send(1, "server/discover", map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": currentMCPProtocolVersion, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}})
	result := send(2, "tools/call", map[string]any{"name": "kata_create", "arguments": map[string]any{"title": "fix the login bug", "idempotency_key": "login-bug"}})
	require.Equal(t, true, result["isError"], "%v", result)
	require.Empty(t, alias, "a rejected create must not attach a Git alias to the excluded project")
}

func TestMCPCreateResolvesRepositoryAlias(t *testing.T) {
	for _, tc := range []struct {
		name        string
		aliasExists bool
		wantID      int64
	}{
		{name: "renamed project", aliasExists: true, wantID: 42},
		{name: "new repository link", wantID: 43},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupKataEnv(t)
			workspace := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = 1\n[project]\nname = 'api'\n"), 0600))
			require.NoError(t, os.Mkdir(filepath.Join(workspace, ".git"), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/example/repo.git\n"), 0600))
			var linked bool
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Name  string `json:"name"`
					Alias struct {
						Identity string `json:"identity"`
					} `json:"alias"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/projects" {
					_, _ = io.WriteString(w, `{"projects":[{"id":42,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","name":"api-v2","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"},{"id":43,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAB","name":"api","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"}]}`)
					return
				}
				if body.Alias.Identity != "" {
					if tc.aliasExists {
						_, _ = io.WriteString(w, `{"project":{"id":42,"name":"api-v2"}}`)
						return
					}
					if body.Name == "" {
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `{"error":{"code":"project_not_initialized","message":"alias not registered"}}`)
						return
					}
					linked = true
				}
				_, _ = io.WriteString(w, `{"project":{"id":43,"name":"api"}}`)
			}))
			t.Cleanup(daemon.Close)
			id, err := resolveScopedCreateProjectID(daemonAPI{ctx: t.Context(), client: daemon.Client(), baseURL: daemon.URL}, workspace)
			require.NoError(t, err)
			require.Equal(t, tc.wantID, id)
			require.False(t, linked, "resolving a project must not attach a repository alias")
		})
	}
}

func TestMCPCreateTriesWorkspaceNameWhenAliasNamesAreTaken(t *testing.T) {
	setupKataEnv(t)
	workspace := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = 1\n[project]\nname = 'api'\n"), 0600))
	require.NoError(t, os.Mkdir(filepath.Join(workspace, ".git"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/example/repo.git\n"), 0600))
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body struct {
			Alias *struct{} `json:"alias"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Alias != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":"validation","message":"every project name derived from github.com/example/repo is taken"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"project":{"id":42,"name":"api"}}`)
	}))
	t.Cleanup(daemon.Close)
	id, err := resolveScopedCreateProjectID(daemonAPI{ctx: t.Context(), client: daemon.Client(), baseURL: daemon.URL}, workspace)
	require.NoError(t, err)
	require.Equal(t, int64(42), id)
}

func TestMCPScopedCreateExcludedAliasDoesNotRewriteWorkspace(t *testing.T) {
	setupKataEnv(t)
	workspace := t.TempDir()
	configPath := filepath.Join(workspace, ".kata.toml")
	const config = "version = 1\n[project]\nname = 'api'\n"
	require.NoError(t, os.WriteFile(configPath, []byte(config), 0600))
	require.NoError(t, os.Mkdir(filepath.Join(workspace, ".git"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/example/repo.git\n"), 0600))
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/projects" {
			_, _ = io.WriteString(w, `{"projects":[{"id":42,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","name":"api-v2","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"},{"id":43,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAB","name":"api","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"}]}`)
			return
		}
		var body struct {
			Alias *struct{} `json:"alias"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Alias != nil {
			_, _ = io.WriteString(w, `{"project":{"id":42,"name":"api-v2"}}`)
		} else {
			_, _ = io.WriteString(w, `{"project":{"id":43,"name":"api"}}`)
		}
	}))
	t.Cleanup(daemon.Close)
	id, err := resolveScopedCreateProjectID(daemonAPI{ctx: t.Context(), client: daemon.Client(), baseURL: daemon.URL}, workspace)
	require.NoError(t, err)
	require.Equal(t, int64(42), id)
	contents, err := os.ReadFile(configPath) //nolint:gosec // G304: test-owned config.
	require.NoError(t, err)
	require.Equal(t, config, string(contents))
}

func TestMCPScopedCreateFollowsAliasWhenOldNameIsExcluded(t *testing.T) {
	setupKataEnv(t)
	workspace := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = 1\n[project]\nname = 'api'\n"), 0600))
	require.NoError(t, os.Mkdir(filepath.Join(workspace, ".git"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/example/repo.git\n"), 0600))
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Alias *struct{} `json:"alias"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/projects":
			_, _ = io.WriteString(w, `{"projects":[{"id":42,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","name":"api-v2","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"},{"id":43,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAB","name":"api","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"}]}`)
		case body.Alias != nil:
			_, _ = io.WriteString(w, `{"project":{"id":42,"name":"api-v2"}}`)
		default:
			_, _ = io.WriteString(w, `{"project":{"id":43,"name":"api"}}`)
		}
	}))
	t.Cleanup(daemon.Close)
	id, err := resolveScopedCreateProjectID(daemonAPI{ctx: t.Context(), client: daemon.Client(), baseURL: daemon.URL}, workspace)
	require.NoError(t, err)
	require.Equal(t, int64(42), id)
	config, err := os.ReadFile(filepath.Join(workspace, ".kata.toml")) //nolint:gosec // G304: test-owned config under TempDir.
	require.NoError(t, err)
	require.Equal(t, "version = 1\n[project]\nname = 'api'\n", string(config))
}

func TestMCPAllCreatesInLinkedRepository(t *testing.T) {
	for _, args := range [][]string{{"--all"}, {"--projects", "spoke-project"}} {
		t.Run(args[0], func(t *testing.T) {
			setupKataEnv(t)
			t.Setenv("KATA_AUTHOR", "example-agent")
			workspace := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = 1\n[project]\nname = 'spoke-project'\n"), 0600))
			t.Chdir(workspace)
			resolveCalls := 0
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveMCPTestHealth(w, r) {
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/projects/resolve":
					resolveCalls++
					if resolveCalls == 1 {
						http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
						return
					}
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
			command.SetArgs(append([]string{"mcp", "serve"}, args...))
			command.SetContext(context.WithValue(t.Context(), internalclient.BaseURLKey{}, daemon.URL))
			done := make(chan error, 1)
			go func() { done <- command.Execute(); _ = out.Close() }()
			t.Cleanup(func() { _ = input.Close(); _ = output.Close(); <-done })
			reader := bufio.NewReader(output)
			send := mcpTestSender(t, input, reader)
			send(1, "server/discover", map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": currentMCPProtocolVersion, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}})
			failed := send(2, "tools/call", map[string]any{"name": "kata_create", "arguments": map[string]any{"title": "fix the login bug", "idempotency_key": "login-bug"}})
			require.Equal(t, true, failed["isError"], "%v", failed)
			result := send(3, "tools/call", map[string]any{"name": "kata_create", "arguments": map[string]any{"title": "fix the login bug", "idempotency_key": "login-bug"}})
			require.NotEqual(t, true, result["isError"], "%v", result)
			require.Equal(t, "spoke-project", result["structuredContent"].(map[string]any)["project"].(map[string]any)["name"])
		})
	}
}

func TestMCPCreateKeepsRepositoryIdentityAfterRename(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	workspace := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = 1\n[project]\nname = 'api'\n"), 0600))
	require.NoError(t, os.Mkdir(filepath.Join(workspace, ".git"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/example/repo.git\n"), 0600))
	t.Chdir(workspace)
	linked, renamed := false, false
	var paths []string
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveMCPTestHealth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/ui/telemetry":
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/projects":
			if renamed {
				_, _ = io.WriteString(w, `{"projects":[{"id":42,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","name":"api-renamed"},{"id":43,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAB","name":"api"}]}`)
			} else {
				_, _ = io.WriteString(w, `{"projects":[{"id":42,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","name":"api"}]}`)
			}
		case "/api/v1/projects/resolve":
			var body struct {
				Name  string    `json:"name"`
				Alias *struct{} `json:"alias"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Alias != nil && body.Name == "" && !linked {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"code":"project_not_initialized","message":"unknown alias"}}`)
				return
			}
			if body.Alias != nil && body.Name != "" {
				linked = true
			}
			if renamed && body.Alias == nil {
				_, _ = io.WriteString(w, `{"project":{"id":43,"name":"api"}}`)
			} else {
				_, _ = io.WriteString(w, `{"project":{"id":42,"name":"api"}}`)
			}
		default:
			paths = append(paths, r.URL.Path)
			_, _ = io.WriteString(w, `{"changed":true,"issue":{"id":1,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV","project_id":42,"project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","short_id":"abc1","title":"work","status":"open","author":"example-agent","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z","updated_at":"2026-08-11T00:00:00Z"},"event":{"id":9,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAW","type":"issue.created","actor":"example-agent","content_hash":"hash","created_at":"2026-08-11T00:00:00Z","origin_instance_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAX","payload":"{}","project_id":42,"project_name":"api","project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA"}}`)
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
	send := mcpTestSender(t, input, bufio.NewReader(output))
	send(1, "server/discover", map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": currentMCPProtocolVersion, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}})
	first := send(2, "tools/call", map[string]any{"name": "kata_create", "arguments": map[string]any{"title": "work", "idempotency_key": "first"}})
	require.NotEqual(t, true, first["isError"], "%v", first)
	renamed = true
	second := send(3, "tools/call", map[string]any{"name": "kata_create", "arguments": map[string]any{"title": "work", "idempotency_key": "second"}})
	require.NotEqual(t, true, second["isError"], "%v", second)
	require.Equal(t, []string{"/api/v1/projects/42/issues", "/api/v1/projects/42/issues"}, paths)
}

func TestMCPCreateLinksCheckedProjectDuringRename(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	workspace := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = 1\n[project]\nname = 'api'\n"), 0600))
	require.NoError(t, os.Mkdir(filepath.Join(workspace, ".git"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/example/repo.git\n"), 0600))
	t.Chdir(workspace)
	var renamed, resolvedName bool
	var aliasProject int
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveMCPTestHealth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects":
			_, _ = io.WriteString(w, `{"projects":[{"id":42,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","name":"api"}]}`)
			if resolvedName {
				renamed = true // Rename project 42 and reuse its name after the scope snapshot.
			}
		case "/api/v1/projects/resolve":
			var body struct {
				Name  string    `json:"name"`
				Alias *struct{} `json:"alias"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Alias != nil && body.Name == "" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"code":"project_not_initialized","message":"unknown alias"}}`)
				return
			}
			id := 42
			if renamed && body.Name == "api" {
				id = 43
			}
			if body.Alias != nil {
				aliasProject = id
			} else if body.Name != "" {
				resolvedName = true
			}
			_, _ = io.WriteString(w, fmt.Sprintf(`{"project":{"id":%d,"name":"api"}}`, id))
		case "/api/v1/projects/42/issues":
			_, _ = io.WriteString(w, `{"changed":true,"issue":{"id":1,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV","project_id":42,"project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","short_id":"abc1","title":"work","status":"open","author":"example-agent","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z","updated_at":"2026-08-11T00:00:00Z"},"event":{"id":9,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAW","type":"issue.created","actor":"example-agent","content_hash":"hash","created_at":"2026-08-11T00:00:00Z","origin_instance_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAX","payload":"{}","project_id":42,"project_name":"api","project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA"}}`)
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
	command.SetArgs([]string{"mcp", "serve", "--projects", "api"})
	command.SetContext(context.WithValue(t.Context(), internalclient.BaseURLKey{}, daemon.URL))
	done := make(chan error, 1)
	go func() { done <- command.Execute(); _ = out.Close() }()
	t.Cleanup(func() { _ = input.Close(); _ = output.Close(); <-done })
	send := mcpTestSender(t, input, bufio.NewReader(output))
	send(1, "server/discover", map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": currentMCPProtocolVersion, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}})
	result := send(2, "tools/call", map[string]any{"name": "kata_create", "arguments": map[string]any{"title": "work", "idempotency_key": "first"}})
	require.NotEqual(t, true, result["isError"], "%v", result)
	require.Equal(t, 42, aliasProject, "the repository alias must stay with the project accepted by scope")
}

func TestMCPLinkedCreateRequiresDaemonThatCanRecordAlias(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	workspace := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = 1\n[project]\nname = 'api'\n"), 0600))
	require.NoError(t, os.Mkdir(filepath.Join(workspace, ".git"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/example/repo.git\n"), 0600))
	t.Chdir(workspace)
	var creates int
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = io.WriteString(w, `{"ok":true,"api_schema_version":"0.131.0"}`)
		case "/api/v1/projects":
			_, _ = io.WriteString(w, `{"projects":[{"id":42,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","name":"api"}]}`)
		case "/api/v1/projects/resolve":
			var body struct {
				Alias *struct{} `json:"alias"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Alias != nil {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"code":"project_not_initialized","message":"unknown alias"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"project":{"id":42,"name":"api"}}`)
		case "/api/v1/projects/42/issues":
			creates++
			_, _ = io.WriteString(w, `{"changed":true,"issue":{"id":1,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV","project_id":42,"project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","short_id":"abc1","title":"work","status":"open","author":"example-agent","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z","updated_at":"2026-08-11T00:00:00Z"},"event":{"id":9,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAW","type":"issue.created","actor":"example-agent","content_hash":"hash","created_at":"2026-08-11T00:00:00Z","origin_instance_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAX","payload":"{}","project_id":42,"project_name":"api","project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA"}}`)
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
	send := mcpTestSender(t, input, bufio.NewReader(output))
	send(1, "server/discover", map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": currentMCPProtocolVersion, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}})
	implicit := send(2, "tools/call", map[string]any{"name": "kata_create", "arguments": map[string]any{"title": "work", "idempotency_key": "implicit"}})
	explicit := send(3, "tools/call", map[string]any{"name": "kata_create", "arguments": map[string]any{"project": "api", "title": "work", "idempotency_key": "explicit"}})
	require.NotEqual(t, true, explicit["isError"], "%v", explicit)
	require.Equal(t, true, implicit["isError"], "%v", implicit)
	require.Contains(t, fmt.Sprint(implicit), "upgrade the daemon")
	require.Equal(t, 1, creates, "only the explicit create should reach the daemon")
}
