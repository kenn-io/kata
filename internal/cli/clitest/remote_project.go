package clitest

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/testenv"
)

// ProjectInitHint is the hint that kata prints for a folder without a project.
const ProjectInitHint = `run "kata init --project <name>" in the workspace root, or pass --project <name>`

const unboundRemoteProjectMessage = `no .kata.toml ancestor and no git ancestor`

// UnboundRemoteProjectError is the error for a folder that a remote daemon
// cannot match to a project.
func UnboundRemoteProjectError() *cli.Error {
	return &cli.Error{
		Message: unboundRemoteProjectMessage, Hint: ProjectInitHint, Kind: cli.KindNotFound,
		Code: "project_not_initialized", ExitCode: cli.ExitNotFound,
	}
}

// ProjectResolutionRequest is one request that ProjectResolutionProxy saw.
type ProjectResolutionRequest struct {
	Path          string
	Authorization string
	Body          map[string]any
}

// ProjectResolutionRecorder keeps the requests that ProjectResolutionProxy
// saw.
type ProjectResolutionRecorder struct {
	mu       sync.Mutex
	requests []ProjectResolutionRequest
}

// Take returns the recorded requests and clears them.
func (r *ProjectResolutionRecorder) Take() []ProjectResolutionRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	requests := r.requests
	r.requests = nil
	return requests
}

// ProjectResolutionProxy forwards requests to the daemon and records them. It
// substitutes only legacy paths, to model separate client/daemon filesystems.
// Requests still run through the real daemon's authentication and storage.
func ProjectResolutionProxy(t *testing.T, env *testenv.Env, daemonPath string) (*httptest.Server, *ProjectResolutionRecorder) {
	t.Helper()
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	recorder := &ProjectResolutionRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/projects") {
			var body map[string]any
			if r.Body != nil {
				data, readErr := io.ReadAll(r.Body)
				if readErr != nil {
					http.Error(w, readErr.Error(), http.StatusBadRequest)
					return
				}
				if len(data) > 0 {
					if err := json.Unmarshal(data, &body); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
				}
				recorder.mu.Lock()
				recorder.requests = append(recorder.requests, ProjectResolutionRequest{r.URL.Path, r.Header.Get("Authorization"), maps.Clone(body)})
				recorder.mu.Unlock()
				if daemonPath != "" && r.URL.Path == "/api/v1/projects/resolve" && body["start_path"] != nil {
					body["start_path"] = daemonPath
					encoded, marshalErr := json.Marshal(body)
					if marshalErr != nil {
						http.Error(w, marshalErr.Error(), http.StatusBadRequest)
						return
					}
					data = encoded
				}
				r.Body = io.NopCloser(bytes.NewReader(data))
				r.ContentLength = int64(len(data))
			} else {
				recorder.mu.Lock()
				recorder.requests = append(recorder.requests, ProjectResolutionRequest{Path: r.URL.Path, Authorization: r.Header.Get("Authorization")})
				recorder.mu.Unlock()
			}
		}
		r.Host = target.Host
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server, recorder
}

// SelectProjectResolutionRemote points a workspace at a remote daemon through
// the named source and returns the extra arguments for the command.
func SelectProjectResolutionRemote(t *testing.T, env *testenv.Env, workspace, endpoint, source string) []string {
	t.Helper()
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_AUTH_TOKEN", "fixture-token")
	switch source {
	case "environment":
		t.Setenv("KATA_SERVER", endpoint)
	case "workspace":
		require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.local.toml"),
			[]byte(fmt.Sprintf("version = 1\n[server]\nurl = %q\n", endpoint)), 0o600))
	case "active", "named":
		// The catalog credential must win over a configured local token.
		// An explicit KATA_AUTH_TOKEN is a deliberate override, so clear it.
		t.Setenv("KATA_AUTH_TOKEN", "")
		catalog := fmt.Sprintf("[auth]\ntoken = \"unrelated-token\"\n[[daemon]]\nname = \"example-remote\"\nurl = %q\ntoken = \"fixture-token\"\n", endpoint)
		if source == "active" {
			catalog = "active_daemon = \"example-remote\"\n" + catalog
		}
		require.NoError(t, os.WriteFile(filepath.Join(env.Home, "config.toml"), []byte(catalog), 0o600))
		if source == "named" {
			return []string{"--daemon", "example-remote"}
		}
	default:
		t.Fatalf("unknown remote source %q", source)
	}
	return nil
}
