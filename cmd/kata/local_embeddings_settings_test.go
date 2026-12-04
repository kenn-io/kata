package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/telemetry"
	"go.kenn.io/kata/internal/testenv"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
)

func TestLocalEmbeddingsSetupStatus(t *testing.T) {
	home := clearLocalEmbeddingsEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(home, ".kenn"), []byte("unrelated file"), 0o600))
	for _, tc := range []struct{ provider, url string }{
		{"ollama", "http://127.0.0.1:11434/v1"},
		{"other", "https://embeddings.example/v1"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			cfg, err := config.ParseSearchConfig(fmt.Appendf(nil, "[search.embeddings]\nbase_url = %q\nmodel = \"nomic-embed-text\"\ndims = 768\n", tc.url))
			require.NoError(t, err)
			setup := &localEmbeddingsSetup{embeddings: cfg.Embeddings}
			status, err := setup.Status(t.Context())
			require.NoError(t, err, "configured external search does not use the shared local installation")
			require.Equal(t, tc.provider, status.Provider)
			require.False(t, status.CanChange)
		})
	}
}

func TestLocalEmbeddingsRestart(t *testing.T) {
	previous := localEmbeddingsInspect
	localEmbeddingsInspect = func(context.Context, embedlocal.Options) (embedlocal.Status, error) { return embedlocal.Status{}, nil }
	t.Cleanup(func() { localEmbeddingsInspect = previous })
	startErr := errors.New("run kata daemon restart")
	exitErr := errors.New("set KATA_HOME and retry")
	for _, tc := range []struct {
		name              string
		callback          bool
		startErr, exitErr error
		attempts, calls   int
		wantErr           error
		canRestart        bool
	}{
		{name: "repeated request", callback: true, attempts: 2, calls: 1},
		{name: "missing callback", attempts: 1, wantErr: daemon.ErrLocalEmbeddingsBusy},
		{name: "start failure", callback: true, startErr: startErr, attempts: 1, calls: 1, wantErr: startErr, canRestart: true},
		{name: "helper exit", callback: true, attempts: 1, calls: 1, exitErr: exitErr, canRestart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			setup := &localEmbeddingsSetup{job: &api.LocalEmbeddingsJob{State: "restart"}}
			if tc.callback {
				setup.restart = func() error { calls++; return tc.startErr }
			}
			status, err := setup.Status(t.Context())
			require.NoError(t, err)
			require.Equal(t, tc.callback, status.CanRestart)
			for range tc.attempts {
				require.ErrorIs(t, setup.Restart(t.Context()), tc.wantErr)
			}
			if tc.exitErr != nil {
				setup.restartExited(tc.exitErr)
			}
			status, err = setup.Status(t.Context())
			require.NoError(t, err)
			require.Equal(t, "restart", status.Job.State)
			require.Equal(t, tc.canRestart, status.CanRestart)
			require.Equal(t, tc.calls, calls)
			if tc.startErr != nil || tc.exitErr != nil {
				require.Equal(t, "Couldn't restart the server. Try again.", status.Job.Error)
			}
		})
	}
	t.Run("status during restart start", func(t *testing.T) {
		started, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		setup := &localEmbeddingsSetup{job: &api.LocalEmbeddingsJob{State: "restart"}, restart: func() error {
			close(started)
			<-release
			return nil
		}}
		go func() { finished <- setup.Restart(t.Context()) }()
		defer func() { close(release); <-finished }()
		<-started
		statusDone := make(chan api.LocalEmbeddingsStatus, 1)
		go func() { status, _ := setup.Status(t.Context()); statusDone <- status }()
		select {
		case status := <-statusDone:
			require.Equal(t, "restart", status.Job.State)
			require.False(t, status.CanRestart)
			require.True(t, status.RestartInProgress)
		case <-time.After(time.Second):
			t.Fatal("status blocked while restart was starting")
		}
	})
}

func TestLocalEmbeddingsSetupSavesUntilManualRestart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		postgres func(*testing.T, context.Context) (string, func())
		ready    bool
	}{
		{"SQLite", nil, true},
		{"Postgres without pgvector", testenv.NewPlainPostgresContainer, false},
		{"Postgres with pgvector", testenv.NewPostgresWithPgvectorContainer, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearLocalEmbeddingsEnv(t)
			resetFlags(t)
			home := setupKataEnv(t)
			t.Setenv("PORT", "")
			t.Setenv("KATA_SERVER", "")
			t.Setenv("KATA_DSN", "")
			t.Setenv("KATA_AUTH_TOKEN", "")
			t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")
			if tc.postgres != nil {
				if testing.Short() {
					t.Skip("requires postgres testcontainer")
				}
				dsn, cleanup := tc.postgres(t, t.Context())
				t.Cleanup(cleanup)
				t.Setenv("KATA_DSN", dsn)
				t.Setenv("KATA_POSTGRES_ALLOW_INSECURE", "1")
			}
			path := filepath.Join(home, "config.toml")
			original := []byte("# example configuration\n")
			require.NoError(t, os.WriteFile(path, original, 0o600))
			oldTelemetry := newTelemetryReporter
			newTelemetryReporter = func(telemetry.Options) telemetry.Client { return &fakeTelemetryReporter{} }
			t.Cleanup(func() { newTelemetryReporter = oldTelemetry })
			provider := testenv.NewEmbeddingServer(t, func(string) []float32 {
				v := make([]float32, 768)
				v[0] = 1
				return v
			})
			oldEndpoint, oldInstall := localEmbeddingsEndpoint, localEmbeddingsInstall
			t.Cleanup(func() { localEmbeddingsEndpoint, localEmbeddingsInstall = oldEndpoint, oldInstall })
			var installs atomic.Int32
			localEmbeddingsEndpoint = func(context.Context, embedlocal.Options) (string, error) {
				if installs.Load() == 0 {
					return "", embedlocal.ErrNotFound
				}
				return provider.URL, nil
			}
			localEmbeddingsInstall = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
				installs.Add(1)
				return embedlocal.Installation{Executable: "/example/kennembed"}, nil
			}
			launch := func() (string, func()) {
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() { done <- runDaemonWithListen(ctx, "127.0.0.1:0", false, false) }()
				var once sync.Once
				stop := func() {
					once.Do(func() {
						cancel()
						select {
						case err := <-done:
							require.NoError(t, err)
						case <-time.After(30 * time.Second):
							t.Fatal("daemon shutdown timed out")
						}
					})
				}
				t.Cleanup(stop)
				namespace, err := daemonruntime.NewNamespace()
				require.NoError(t, err)
				runtimePath, err := (kitdaemon.RuntimeStore{Dir: namespace.DataDir}).Path(os.Getpid())
				require.NoError(t, err)
				var record daemonRuntimeRecordJSON
				require.Eventually(t, func() bool { //nolint:kennlint // sleeptest: observes the daemon's runtime publication
					body, err := os.ReadFile(runtimePath) // #nosec G304 -- isolated test runtime path
					return err == nil && json.Unmarshal(body, &record) == nil
				}, 5*time.Second, 10*time.Millisecond)
				return "http://" + record.Address, stop
			}
			client := &http.Client{Timeout: time.Second}
			baseURL, stop := launch()
			request := func(method, path, body string, expected int, output any) {
				req, err := http.NewRequestWithContext(t.Context(), method, baseURL+path, strings.NewReader(body))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				response, err := client.Do(req)
				require.NoError(t, err)
				defer func() { _ = response.Body.Close() }()
				require.Equal(t, expected, response.StatusCode)
				if output != nil {
					require.NoError(t, json.NewDecoder(response.Body).Decode(output))
				}
			}
			var project struct {
				Project struct {
					ID int64 `json:"id"`
				} `json:"project"`
			}
			request("POST", "/api/v1/projects", `{"name":"example-project","actor":"tester"}`, 200, &project)
			request("POST", fmt.Sprintf("/api/v1/projects/%d/issues", project.Project.ID), `{"title":"Repair the bicycle brakes","actor":"tester"}`, 200, nil)
			request("POST", "/api/v1/embeddings/local", `{}`, 202, nil)
			var status api.LocalEmbeddingsStatus
			require.Eventually(t, func() bool { //nolint:kennlint // sleeptest: observes the admitted setup worker
				request("GET", "/api/v1/embeddings/local", "", 200, &status)
				return status.Job != nil && (status.Job.State == "restart" || status.Job.State == "failed")
			}, 5*time.Second, 10*time.Millisecond)
			require.Equal(t, "none", status.Provider, "the running daemon keeps its startup configuration")
			data, err := os.ReadFile(path) // #nosec G304 -- configuration in the isolated test home
			require.NoError(t, err)
			if tc.ready {
				require.Equal(t, "restart", status.Job.State, status.Job.Error)
				require.False(t, status.CanChange)
			} else {
				require.Equal(t, "failed", status.Job.State)
				require.Equal(t, "Couldn't prepare the database for search. Check database access and pgvector.", status.Job.Error)
				require.Zero(t, installs.Load())
				require.Equal(t, original, data)
				require.True(t, status.CanChange, "the owner can retry after database preparation")
			}
			search := func() (string, int, error) {
				out, stderr, err := executeRootCapture(t, contextWithBaseURL(t.Context(), baseURL), "--json", "--project", "example-project", "search", "bicycle")
				if err != nil {
					return "", 0, fmt.Errorf("search: %w: %s", err, stderr)
				}
				var result struct {
					Mode    string `json:"mode"`
					Results []any  `json:"results"`
				}
				err = json.Unmarshal([]byte(out), &result)
				return result.Mode, len(result.Results), err
			}
			stop()
			baseURL, _ = launch()
			wantMode := "lexical"
			if tc.ready {
				saved, err := os.ReadFile(path) // #nosec G304 -- isolated test configuration
				require.NoError(t, err)
				require.Equal(t, data, saved, "startup preserves the saved configuration")
				request("GET", "/api/v1/embeddings/local", "", 200, &status)
				require.Equal(t, "built_in", status.Provider)
				wantMode = "hybrid"
			}
			require.Eventually(t, func() bool { //nolint:kennlint // sleeptest: waits for the real reconciler after explicit restart
				mode, count, err := search()
				return err == nil && mode == wantMode && count == 1
			}, 10*time.Second, 20*time.Millisecond)
		})
	}
}

func TestLocalEmbeddingsTurnOnPreservesProviderSavedAfterStartup(t *testing.T) {
	clearLocalEmbeddingsEnv(t)
	home := setupKataEnv(t)
	original := []byte("[search.embeddings]\nbase_url = \"http://127.0.0.1:11434/v1\"\nmodel = \"nomic-embed-text\"\ndims = 768\n")
	path := filepath.Join(home, "config.toml")
	require.NoError(t, os.WriteFile(path, original, 0o600))
	var run func(context.Context)
	setup := &localEmbeddingsSetup{start: func(work func(context.Context)) bool { run = work; return true }}
	require.NoError(t, setup.TurnOn(t.Context()))
	require.ErrorIs(t, setup.TurnOn(t.Context()), daemon.ErrLocalEmbeddingsBusy)
	run(t.Context())
	require.Equal(t, "restart", setup.job.State)
	got, err := os.ReadFile(path) // #nosec G304 -- configuration in the isolated test home
	require.NoError(t, err)
	require.Equal(t, original, got, "a page loaded while search was off cannot switch a provider saved later")
}

func TestLocalEmbeddingsTurnOnConfigFailures(t *testing.T) {
	for _, tc := range []struct {
		name, baseURL, config, want string
		endpointFailure, dangling   bool
	}{
		{name: "provider override", baseURL: "http://example.test", want: "An administrator must unset KATA_SEARCH_EMBEDDINGS_BASE_URL before turning on built-in search."},
		{name: "invalid config", config: "[search.embeddings]\nbase_url = 'https://example.com'\n", want: "Couldn't turn on search by meaning because the search settings are invalid. An administrator must fix them first."},
		{name: "missing config link target", dangling: true, want: "The config.toml link points to a missing file. Create its target or remove the link, then try again."},
		{name: "endpoint unavailable", endpointFailure: true, want: "Search setup stopped. Check the server logs for details."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearLocalEmbeddingsEnv(t)
			home := setupKataEnv(t)
			t.Setenv("KATA_SEARCH_EMBEDDINGS_BASE_URL", tc.baseURL)
			if tc.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.config), 0o600))
			}
			if tc.dangling {
				if err := os.Symlink("missing.toml", filepath.Join(home, "config.toml")); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			}
			var run func(context.Context)
			setup := &localEmbeddingsSetup{start: func(work func(context.Context)) bool { run = work; return true }}
			if tc.endpointFailure {
				oldEndpoint := localEmbeddingsEndpoint
				t.Cleanup(func() { localEmbeddingsEndpoint = oldEndpoint })
				localEmbeddingsEndpoint = func(context.Context, embedlocal.Options) (string, error) {
					return "", errors.New("endpoint unavailable")
				}
			}
			require.NoError(t, setup.TurnOn(t.Context()))
			run(t.Context())
			require.Equal(t, "failed", setup.job.State)
			require.Equal(t, tc.want, setup.job.Error)
		})
	}
}

func TestLocalEmbeddingsTurnOnReportsFailures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		database bool
		want     string
	}{
		{"disk full", fmt.Errorf("download: %w", syscall.ENOSPC), false, "Not enough disk space to turn on search. Free space, then try again."},
		{"server log permission", fmt.Errorf("open server log: %w", os.ErrPermission), false, "The server couldn't access a file or directory. Check its permissions."},
		{"database permissions", &pgconn.PgError{Code: "42501", Message: "permission denied"}, true, "Couldn't prepare the database for search. Check database permissions."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearLocalEmbeddingsEnv(t)
			var run func(context.Context)
			setup := &localEmbeddingsSetup{start: func(work func(context.Context)) bool { run = work; return true }}
			if tc.database {
				setup.vectorReady = func(context.Context) error { return tc.err }
			} else {
				oldEndpoint := localEmbeddingsEndpoint
				t.Cleanup(func() { localEmbeddingsEndpoint = oldEndpoint })
				localEmbeddingsEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "", tc.err }
			}
			require.NoError(t, setup.TurnOn(t.Context()))
			run(t.Context())
			require.Equal(t, tc.want, setup.job.Error)
		})
	}
}

func TestLocalEmbeddingsTurnOnUnwritableConfig(t *testing.T) {
	clearLocalEmbeddingsEnv(t)
	home := setupKataEnv(t)
	oldEndpoint := localEmbeddingsEndpoint
	t.Cleanup(func() { localEmbeddingsEndpoint = oldEndpoint })
	localEmbeddingsEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
		if opts.SkipOllama {
			return "http://localhost:1235/v1", nil
		}
		return "http://localhost:1234/v1", nil
	}
	require.NoError(t, os.Chmod(home, 0o500))                       //nolint:gosec // G302: make the test-owned home unwritable.
	t.Cleanup(func() { require.NoError(t, os.Chmod(home, 0o700)) }) //nolint:gosec // G302: restore access for cleanup.
	probe := filepath.Join(home, "write-probe")
	if err := os.WriteFile(probe, nil, 0o600); err == nil {
		require.NoError(t, os.Remove(probe))
		t.Skip("directory permissions are not enforced")
	} else {
		require.ErrorIs(t, err, os.ErrPermission)
	}
	var run func(context.Context)
	setup := &localEmbeddingsSetup{start: func(work func(context.Context)) bool { run = work; return true }}
	require.NoError(t, setup.TurnOn(t.Context()))
	run(t.Context())
	require.Equal(t, "failed", setup.job.State)
	require.Equal(t, "Couldn't save search settings. Check the configuration directory permissions, then try again.", setup.job.Error)
}

func TestSharedChoiceDaemonStartup(t *testing.T) {
	for _, scenario := range []string{"vector path directory", "preflight", "enabled"} {
		t.Run(scenario, func(t *testing.T) {
			clearLocalEmbeddingsEnv(t)
			resetFlags(t)
			home := setupKataEnv(t)
			t.Setenv("PORT", "")
			t.Setenv("KATA_DSN", "")
			t.Setenv("KATA_AUTH_TOKEN", "")
			t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")
			require.NoError(t, embedlocal.RecordChoice())
			switch scenario {
			case "vector path directory":
				path, err := vectorsPathForDSN(filepath.Join(home, "kata.db"))
				require.NoError(t, err)
				require.NoError(t, os.Mkdir(path, 0o700))
			case "preflight":
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[search.embeddings]\nmodel_context_tokens=32000\nmax_batch_tokens=31999\n"), 0o600))
			}
			if scenario == "enabled" {
				provider := testenv.NewEmbeddingServer(t, func(string) []float32 {
					v := make([]float32, 768)
					v[0] = 1
					return v
				})
				oldEndpoint := localEmbeddingsEndpoint
				t.Cleanup(func() { localEmbeddingsEndpoint = oldEndpoint })
				localEmbeddingsEndpoint = func(context.Context, embedlocal.Options) (string, error) { return provider.URL, nil }
			}
			baseURL := launchDaemon(t)
			status := getJSON[api.LocalEmbeddingsStatus](t, baseURL+"/api/v1/embeddings/local")
			if scenario == "enabled" {
				require.Equal(t, "built_in", status.Provider)
			} else {
				require.Equal(t, "none", status.Provider)
			}
			project := postJSON[struct {
				Project struct {
					ID int64 `json:"id"`
				} `json:"project"`
			}](t, baseURL+"/api/v1/projects", map[string]string{"name": "example-project", "actor": "user-a"})
			projectURL := fmt.Sprintf("%s/api/v1/projects/%d", baseURL, project.Project.ID)
			postJSONOK(t, projectURL+"/issues", map[string]string{"title": "Repair bicycle", "actor": "user-a"})
			result := getJSON[struct {
				Mode    string          `json:"mode"`
				Results []api.SearchHit `json:"results"`
			}](t, projectURL+"/search?q=bicycle")
			if scenario == "enabled" {
				require.Equal(t, "hybrid", result.Mode)
			} else {
				require.Equal(t, "lexical", result.Mode)
			}
			require.Len(t, result.Results, 1)
			require.Equal(t, "Repair bicycle", result.Results[0].Issue.Title)
		})
	}
}
