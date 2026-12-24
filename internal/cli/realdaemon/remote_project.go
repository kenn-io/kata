package realdaemon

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
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/testenv"
)

// ProjectResolutionProxy forwards requests to the daemon and records them. It
// substitutes only legacy paths, to model separate client/daemon filesystems.
// Requests still run through the real daemon's authentication and storage.
func ProjectResolutionProxy(t *testing.T, env *testenv.Env, daemonPath string) (*httptest.Server, *clitest.ProjectResolutionRecorder) {
	t.Helper()
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	recorder := &clitest.ProjectResolutionRecorder{}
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
				recorder.Mu.Lock()
				recorder.Requests = append(recorder.Requests, clitest.ProjectResolutionRequest{Path: r.URL.Path, Authorization: r.Header.Get("Authorization"), Body: maps.Clone(body)})
				recorder.Mu.Unlock()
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
				recorder.Mu.Lock()
				recorder.Requests = append(recorder.Requests, clitest.ProjectResolutionRequest{Path: r.URL.Path, Authorization: r.Header.Get("Authorization")})
				recorder.Mu.Unlock()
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
