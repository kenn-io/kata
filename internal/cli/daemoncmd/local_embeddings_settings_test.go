package daemoncmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedlocal"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/telemetry"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testenv/pgenv"
	kataapi "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestLocalEmbeddingsSetupStatus(t *testing.T) {
	home := clitest.ClearLocalEmbeddingsEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(home, ".kenn"), []byte("unrelated file"), 0o600))
	for _, tc := range []struct{ provider, url string }{
		{"ollama", "http://127.0.0.1:11434/v1"},
		{"other", "https://embeddings.example/v1"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			cfg, err := config.ParseSearchConfig(fmt.Appendf(nil, "[search.embeddings]\nbase_url = %q\nmodel = \"custom-model\"\ndims = 768\n", tc.url))
			require.NoError(t, err)
			client, err := embedding.New(embedding.ClientConfig(cfg.Embeddings))
			require.NoError(t, err)
			setup := &localEmbeddingsSetup{embeddings: cfg.Embeddings, embedder: client}
			status, err := setup.Status(t.Context())
			require.NoError(t, err, "configured external search does not use the shared local installation")
			require.Equal(t, tc.provider, status.Provider)
			require.Equal(t, tc.url, status.Endpoint)
			require.Equal(t, "custom-model", status.Model)
			require.Equal(t, 768, status.Dimensions)
			require.False(t, status.CanChange)
			require.True(t, status.CanTurnOff)
		})
	}
}

func TestLocalEmbeddingsStatusDiscovery(t *testing.T) {
	previous := localEmbeddingsEndpoint
	t.Cleanup(func() { localEmbeddingsEndpoint = previous })
	ec := config.EmbeddingsConfig{Local: true, Model: "nomic-embed-text", Dims: 768}
	clientConfig := embedding.ClientConfig(ec)
	clientConfig.Endpoint = func(context.Context) (string, error) { return "", nil }
	client, err := embedding.New(clientConfig)
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		endpoint string
		err      error
	}{
		{"discovered", "http://127.0.0.1:4600", nil},
		{"server not running", "", embedlocal.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localEmbeddingsEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
				require.True(t, opts.SkipOllama)
				return tc.endpoint, tc.err
			}
			setup := &localEmbeddingsSetup{embeddings: ec, embedder: client}
			status, err := setup.Status(t.Context())
			require.NoError(t, err)
			require.Equal(t, "built_in", status.Provider)
			require.Equal(t, tc.endpoint, status.Endpoint)
		})
	}
}

func TestLocalEmbeddingsSearchDuringDownload(t *testing.T) {
	clitest.ClearLocalEmbeddingsEnv(t)
	old := localEmbeddingsInstall
	t.Cleanup(func() { localEmbeddingsInstall = old })
	release := make(chan struct{})
	localEmbeddingsInstall = func(ctx context.Context, _ embedlocal.InstallOptions) (embedlocal.Installation, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return embedlocal.Installation{}, errors.New("offline")
	}
	base := startDaemonWithFederationConfig(t, "")
	project := clitest.PostJSON[struct {
		Project struct {
			ID int64 `json:"id"`
		} `json:"project"`
	}](t, base+"/api/v1/projects", map[string]string{"name": "example-project", "actor": "tester"})
	url := fmt.Sprintf("%s/api/v1/projects/%d", base, project.Project.ID)
	clitest.PostJSONOK(t, url+"/issues", map[string]string{"title": "Repair bicycle brakes", "actor": "tester"})
	local := base + "/api/v1/embeddings/local"
	code, _, err := clitest.HTTPDoJSON(t.Context(), http.DefaultClient, "POST", local, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, code)
	for _, mode := range []string{"auto", "hybrid", "semantic"} {
		code, body, err := clitest.HTTPDoJSON(t.Context(), http.DefaultClient, "GET", url+"/search?q=bicycle&mode="+mode, nil)
		require.NoError(t, err)
		if mode == "semantic" {
			assert.Equal(t, 503, code)
		} else {
			assert.Equal(t, 200, code)
			assert.Contains(t, string(body), "Repair bicycle brakes")
			assert.Contains(t, string(body), "degraded_reason")
		}
		assert.Contains(t, string(body), "downloading")
	}
	close(release)
	require.Eventually(t, func() bool { //nolint:kennlint // sleeptest: wait for setup to record the failed download
		status := clitest.GetJSON[api.LocalEmbeddingsStatus](t, local)
		return status.Job != nil && status.Job.State == "failed"
	}, time.Second, 10*time.Millisecond)
	code, _, err = clitest.HTTPDoJSON(t.Context(), http.DefaultClient, "GET", url+"/search?q=bicycle&mode=hybrid", nil)
	require.NoError(t, err)
	require.Equal(t, 400, code)
}

func TestLocalEmbeddingsSetupStartsSearch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		postgres func(*testing.T, context.Context) (string, func())
		ready    bool
	}{
		{"SQLite", nil, true},
		{"Postgres without pgvector", pgenv.NewPlainPostgresContainer, false},
		{"Postgres with pgvector", pgenv.NewPostgresWithPgvectorContainer, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.ClearLocalEmbeddingsEnv(t)
			clitest.ResetFlags(t)
			home := clitest.SetupKataEnv(t)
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
			newTelemetryReporter = func(telemetry.Options) telemetry.Client { return &clitest.FakeTelemetryReporter{} }
			t.Cleanup(func() { newTelemetryReporter = oldTelemetry })
			var first, second atomic.Int32
			indexing, canceled := make(chan struct{}), make(chan struct{})
			started, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			provider := testenv.NewEmbeddingServerWithContext(t, func(ctx context.Context, input string) []float32 {
				if strings.Contains(input, "pedaling") {
					close(started)
					<-resume
				}
				if strings.Contains(input, "bicycle") {
					first.Add(1)
				}
				if strings.Contains(input, "helmet") {
					if second.Add(1) == 1 {
						close(indexing)
						select {
						case <-ctx.Done():
							close(canceled)
						case <-t.Context().Done():
						}
						return nil
					}
				}
				v := make([]float32, 384)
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
			baseURL, _ := launch()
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
			request("POST", "/api/v1/embeddings/local", "", 202, nil)
			var status api.LocalEmbeddingsStatus
			require.Eventually(t, func() bool { //nolint:kennlint // sleeptest: observes the admitted setup worker
				status = api.LocalEmbeddingsStatus{}
				request("GET", "/api/v1/embeddings/local", "", 200, &status)
				return status.Job == nil || status.Job.State == "failed"
			}, 5*time.Second, 10*time.Millisecond)

			data, err := os.ReadFile(path) // #nosec G304 -- configuration in the isolated test home
			require.NoError(t, err)
			if tc.ready {
				require.Nil(t, status.Job)
				require.Equal(t, "built_in", status.Provider)
				require.False(t, status.CanChange)
			} else {
				require.Equal(t, "failed", status.Job.State)
				require.Zero(t, installs.Load())
				require.Equal(t, original, data)
				require.True(t, status.CanChange, "the owner can retry after database preparation")
			}
			kata, err := kataapi.NewWithHTTPClient(baseURL, client)
			require.NoError(t, err)
			search := func(query, mode string, count int) {
				t.Helper()
				require.EventuallyWithT(t, func(c *assert.CollectT) { //nolint:kennlint // sleeptest: waits for the real reconciler after live setup
					response, err := kata.SearchIssuesWithResponse(t.Context(), &generated.SearchIssuesRequestOptions{
						PathParams: &generated.SearchIssuesPath{ProjectID: project.Project.ID},
						Query:      &generated.SearchIssuesQuery{Q: query},
					})
					if assert.NoError(c, err) && assert.NotNil(c, response.JSON200) {
						assert.Equal(c, mode, response.JSON200.Mode)
						assert.Len(c, response.JSON200.Results, count)
						assert.Equal(c, fmt.Sprint(mode == "hybrid"), response.Headers200.XKataEmbeddingsConfigured)
					}
				}, 10*time.Second, 20*time.Millisecond)
			}
			if !tc.ready {
				search("bicycle", "lexical", 1)
				return
			}
			search("cycling", "hybrid", 1)
			request("POST", fmt.Sprintf("/api/v1/projects/%d/issues", project.Project.ID), `{"title":"Buy a helmet","actor":"tester"}`, 200, nil)
			select {
			case <-indexing:
			case <-time.After(10 * time.Second):
				t.Fatal("indexer never requested the helmet embedding")
			}
			result := make(chan error, 1)
			go func() {
				mode := generated.Semantic
				response, err := kata.SearchIssuesWithResponse(t.Context(), &generated.SearchIssuesRequestOptions{
					PathParams: &generated.SearchIssuesPath{ProjectID: project.Project.ID},
					Query:      &generated.SearchIssuesQuery{Q: "pedaling", Mode: &mode},
				})
				if err == nil && (response.JSON200 == nil || len(response.JSON200.Results) != 1) {
					err = fmt.Errorf("semantic search: %s", response.Body)
				}
				result <- err
			}()
			select {
			case <-started:
			case err := <-result:
				t.Fatalf("search ended before reaching the provider: %v", err)
			}
			request("DELETE", "/api/v1/embeddings/local", "", 202, &status)
			release()
			require.NoError(t, <-result)
			select {
			case <-canceled:
			case <-time.After(5 * time.Second):
				t.Fatal("turning off search did not cancel the indexer request")
			}
			search("bicycle", "lexical", 1)
			require.Nil(t, status.Job)
			require.True(t, status.CanChange)
			health, err := kata.Health(t.Context())
			require.NoError(t, err)
			require.Nil(t, health.Embeddings)
			request("POST", "/api/v1/embeddings/local", "", 202, nil)
			search("cycling", "hybrid", 2)
			require.EqualValues(t, 1, first.Load())
			require.EqualValues(t, 2, second.Load())
			require.EqualValues(t, 1, installs.Load())
		})
	}
}

func acceptSearch(ec config.EmbeddingsConfig, emb *embedding.Client, _ string) (config.EmbeddingsConfig, *embedding.Client, error) {
	return ec, emb, nil
}

func TestLocalEmbeddingsTurnOnPreservesProviderSavedAfterStartup(t *testing.T) {
	clitest.ClearLocalEmbeddingsEnv(t)
	home := clitest.SetupKataEnv(t)
	original := []byte("[search.embeddings]\nbase_url = \"http://127.0.0.1:11434/v1\"\nmodel = \"custom-model\"\ndims = 768\n")
	path := filepath.Join(home, "config.toml")
	require.NoError(t, os.WriteFile(path, original, 0o600))
	var run func(context.Context)
	setup := &localEmbeddingsSetup{activate: acceptSearch, start: func(work func(context.Context)) bool { run = work; return true }}
	require.NoError(t, setup.TurnOn(t.Context()))
	require.ErrorIs(t, setup.TurnOn(t.Context()), httpd.ErrLocalEmbeddingsBusy)
	run(t.Context())
	require.Nil(t, setup.job)
	require.Equal(t, "custom-model", setup.embedder.Space().Model.Name)
	got, err := os.ReadFile(path) // #nosec G304 -- configuration in the isolated test home
	require.NoError(t, err)
	require.Equal(t, original, got, "a page loaded while search was off cannot switch a provider saved later")
}

func TestLocalEmbeddingsTurnOnFailures(t *testing.T) {
	for _, tc := range []struct {
		name, baseURL, config, want string
		failure                     error
		prepare                     func(*testing.T, *localEmbeddingsSetup, string)
	}{
		{name: "provider override", baseURL: "http://example.test", want: "An administrator must unset KATA_SEARCH_EMBEDDINGS_BASE_URL before turning on built-in search."},
		{name: "invalid config", config: "[search.embeddings]\nbase_url = 'https://example.com'\n", want: "Couldn't turn on search by meaning because the search settings are invalid. An administrator must fix them first."},
		{name: "missing config link target", want: "The config.toml link points to a missing file. Create its target or remove the link, then try again.", prepare: func(t *testing.T, _ *localEmbeddingsSetup, home string) {
			if err := os.Symlink("missing.toml", filepath.Join(home, "config.toml")); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}
		}},
		{name: "activation failure", want: "Search setup stopped. Check the server logs for details.", prepare: func(t *testing.T, setup *localEmbeddingsSetup, _ string) {
			localEmbeddingsEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "http://127.0.0.1:12345/v1", nil }
			setup.activate = func(ec config.EmbeddingsConfig, _ *embedding.Client, _ string) (config.EmbeddingsConfig, *embedding.Client, error) {
				status, err := setup.Status(t.Context())
				require.NoError(t, err)
				require.Equal(t, "downloading", status.Job.State)
				return ec, nil, errors.New("cannot open index")
			}
		}},
		{name: "endpoint unavailable", want: "Search setup stopped. Check the server logs for details.", prepare: func(_ *testing.T, _ *localEmbeddingsSetup, _ string) {
			localEmbeddingsEndpoint = func(context.Context, embedlocal.Options) (string, error) {
				return "", errors.New("endpoint unavailable")
			}
		}},
		{name: "disk full", want: "Not enough disk space to turn on search. Free space, then try again.", prepare: func(_ *testing.T, _ *localEmbeddingsSetup, _ string) {
			localEmbeddingsEndpoint = func(context.Context, embedlocal.Options) (string, error) {
				return "", fmt.Errorf("download: %w", syscall.ENOSPC)
			}
		}},
		{name: "server log permission", want: "The server couldn't access a file or directory. Check its permissions.", prepare: func(_ *testing.T, _ *localEmbeddingsSetup, _ string) {
			localEmbeddingsEndpoint = func(context.Context, embedlocal.Options) (string, error) {
				return "", fmt.Errorf("open server log: %w", os.ErrPermission)
			}
		}},
		{name: "database permissions", want: "Couldn't prepare the database for search. Check database permissions.", prepare: func(_ *testing.T, setup *localEmbeddingsSetup, _ string) {
			setup.vectorReady = func(context.Context) error { return &pgconn.PgError{Code: "42501", Message: "permission denied"} }
		}},
		{name: "database unavailable", want: "Couldn't prepare the database for search. Check database access and pgvector.", prepare: func(_ *testing.T, setup *localEmbeddingsSetup, _ string) {
			setup.vectorReady = func(context.Context) error { return errors.New("database unavailable") }
		}},
		{name: "download connection refused", want: "Couldn't download search files. Check the server's network connection, then try again.", prepare: func(_ *testing.T, _ *localEmbeddingsSetup, _ string) {
			localEmbeddingsEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "", embedlocal.ErrNotFound }
			localEmbeddingsInstall = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
				return embedlocal.Installation{}, fmt.Errorf("download model: %w", &url.Error{Op: "Get", URL: "https://example.com/model", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}})
			}
		}},
		{name: "config write permission", failure: configWriteError{os.ErrPermission}, want: "Couldn't save search settings. Check the configuration directory permissions, then try again."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.failure != nil {
				require.Equal(t, tc.want, localEmbeddingsFailureMessage(tc.failure, false))
				return
			}
			clitest.ClearLocalEmbeddingsEnv(t)
			home := clitest.SetupKataEnv(t)
			t.Setenv("KATA_SEARCH_EMBEDDINGS_BASE_URL", tc.baseURL)
			if tc.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.config), 0o600))
			}
			oldEndpoint, oldInstall := localEmbeddingsEndpoint, localEmbeddingsInstall
			t.Cleanup(func() { localEmbeddingsEndpoint, localEmbeddingsInstall = oldEndpoint, oldInstall })
			stubLocalEmbeddingsInstall(t)
			var run func(context.Context)
			setup := &localEmbeddingsSetup{activate: acceptSearch, start: func(work func(context.Context)) bool { run = work; return true }}
			if tc.prepare != nil {
				tc.prepare(t, setup, home)
			}
			require.NoError(t, setup.TurnOn(t.Context()))
			run(t.Context())
			require.Equal(t, "failed", setup.job.State)
			require.Equal(t, tc.want, setup.job.Error)
			if tc.name == "activation failure" {
				status, err := setup.Status(t.Context())
				require.NoError(t, err)
				require.True(t, status.CanChange)
				require.NoFileExists(t, filepath.Join(home, "config.toml"))
			}
		})
	}
}

func TestSharedChoiceDaemonStartup(t *testing.T) {
	for _, scenario := range []string{"vector path directory", "preflight", "enabled"} {
		t.Run(scenario, func(t *testing.T) {
			clitest.ClearLocalEmbeddingsEnv(t)
			clitest.ResetFlags(t)
			home := clitest.SetupKataEnv(t)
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
				stubLocalEmbeddingsInstall(t)
				provider := testenv.NewEmbeddingServer(t, func(string) []float32 {
					v := make([]float32, 384)
					v[0] = 1
					return v
				})
				oldEndpoint := localEmbeddingsEndpoint
				t.Cleanup(func() { localEmbeddingsEndpoint = oldEndpoint })
				localEmbeddingsEndpoint = func(context.Context, embedlocal.Options) (string, error) { return provider.URL, nil }
			}
			baseURL := launchDaemonWithTimeout(t, 10*time.Second)
			status := clitest.GetJSON[api.LocalEmbeddingsStatus](t, baseURL+"/api/v1/embeddings/local")
			if scenario == "enabled" {
				require.Equal(t, "built_in", status.Provider)
				require.Equal(t, embedlocal.Granite30MModel, status.Model)
			} else {
				require.Equal(t, "none", status.Provider)
			}
			project := clitest.PostJSON[struct {
				Project struct {
					ID int64 `json:"id"`
				} `json:"project"`
			}](t, baseURL+"/api/v1/projects", map[string]string{"name": "example-project", "actor": "user-a"})
			projectURL := fmt.Sprintf("%s/api/v1/projects/%d", baseURL, project.Project.ID)
			clitest.PostJSONOK(t, projectURL+"/issues", map[string]string{"title": "Repair bicycle", "actor": "user-a"})
			type searchResult struct {
				Mode           string          `json:"mode"`
				DegradedReason string          `json:"degraded_reason"`
				Results        []api.SearchHit `json:"results"`
			}
			var result searchResult
			if scenario == "enabled" {
				require.EventuallyWithT(t, func(c *assert.CollectT) { //nolint:kennlint // sleeptest: waits for the initial embedding generation
					result = clitest.GetJSON[searchResult](t, projectURL+"/search?q=bicycle")
					assert.Equal(c, "hybrid", result.Mode, "degraded reason: %s", result.DegradedReason)
					if assert.Len(c, result.Results, 1) {
						assert.Equal(c, "Repair bicycle", result.Results[0].Issue.Title)
					}
				}, 10*time.Second, 20*time.Millisecond)
			} else {
				result = clitest.GetJSON[searchResult](t, projectURL+"/search?q=bicycle")
				require.Equal(t, "lexical", result.Mode)
			}
			require.Len(t, result.Results, 1)
			require.Equal(t, "Repair bicycle", result.Results[0].Issue.Title)
		})
	}
}

func TestSharedServerDaemonStartup(t *testing.T) {
	const nemotron = embedlocal.Nemotron35Embed8BModel
	body := strings.Repeat("x", embedding.RecipeSplitMaxRunes) + " Flat tire"
	text := embedding.EmbedText("Repair bicycle", body)
	for _, tc := range []struct {
		name, model                 string
		dims                        int
		listed, wrongWidth          bool
		documentPrefix, queryPrefix string
	}{
		{name: "listed=true", model: "shared-model", dims: 2, listed: true},
		{name: "listed=false", model: "shared-model", dims: 2},
		{name: "nemotron", model: nemotron, dims: 4096, listed: true, documentPrefix: "passage: ", queryPrefix: "query: "},
		{name: "nomic", model: embedlocal.TextModel, dims: 768, listed: true, documentPrefix: "search_document: ", queryPrefix: "search_query: "},
		{name: "embeddinggemma", model: embedlocal.EmbeddingGemma300MModel, dims: 768, listed: true, documentPrefix: "title: none | text: ", queryPrefix: "task: search result | query: "},
		{name: "nemotron 1b", model: embedlocal.Nemotron35Embed1BModel, dims: 2048, listed: true, documentPrefix: "passage: ", queryPrefix: "query: "},
		{name: "nemotron wrong width", model: nemotron, dims: 768, listed: true, wrongWidth: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.ClearLocalEmbeddingsEnv(t)
			clitest.ResetFlags(t)
			clitest.SetupKataEnv(t)
			t.Setenv("PORT", "")
			t.Setenv("KATA_DSN", "")
			t.Setenv("KATA_AUTH_TOKEN", "")
			t.Setenv("KATA_AUTH_TOKEN_FILE", "")
			t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")
			createTask := func(t *testing.T, baseURL, name, title, body string) string {
				t.Helper()
				project := clitest.PostJSON[generated.InitProjectResponse](t, baseURL+"/api/v1/projects", map[string]string{"name": name, "actor": "user-a"})
				path := fmt.Sprintf("/api/v1/projects/%d", project.Project.ID)
				clitest.PostJSONOK(t, baseURL+path+"/issues", map[string]string{"title": title, "body": body, "actor": "user-a"})
				return path
			}
			var projectPath string
			if tc.listed {
				require.True(t, t.Run("seed", func(t *testing.T) {
					baseURL := launchDaemonWithTimeout(t, 30*time.Second)
					projectPath = createTask(t, baseURL, "example-project", "Repair bicycle", body)
					createTask(t, baseURL, "other-project", "Replace tube", "Flat tire")
				}))
			}
			var mu sync.Mutex
			var inputs []embedclient.Input
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Model      string              `json:"model"`
					Dimensions int                 `json:"dimensions"`
					Inputs     []embedclient.Input `json:"inputs"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				assert.Equal(t, "/v1/embed", r.URL.Path)
				assert.Equal(t, tc.model, request.Model)
				assert.Equal(t, tc.dims, request.Dimensions)
				mu.Lock()
				inputs = append(inputs, request.Inputs...)
				mu.Unlock()
				data := make([]map[string]any, len(request.Inputs))
				for i, input := range request.Inputs {
					// Only the tail and the other project's issue match "puncture".
					vector := make([]float32, tc.dims)
					if input.Role == "query" || strings.HasSuffix(input.Text, "Flat tire") {
						vector[0] = 1
					} else {
						vector[1] = 1
					}
					data[i] = map[string]any{"index": i, "embedding": vector}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			}))
			t.Cleanup(provider.Close)
			apps := []string{"other"}
			if tc.listed {
				apps = append(apps, "kata")
			}
			require.NoError(t, embedlocal.RecordServer(t.Context(), embedlocal.Server{URL: provider.URL + "/v1", Model: tc.model, Dimensions: tc.dims, Apps: apps}))
			if tc.wrongWidth {
				// A bad named server must not silently select a recorded built-in model.
				require.NoError(t, embedlocal.RecordChoice())
				startup, err := preflightDaemonStartup(t.Context(), "", false, false)
				require.NoError(t, err)
				require.ErrorContains(t, startup.ChoiceErr, "requires 4096 dimensions, got 768")
				require.Nil(t, startup.Embedder)
			}
			baseURL := launchDaemonWithTimeout(t, 30*time.Second)
			if !tc.listed {
				projectPath = createTask(t, baseURL, "example-project", "Repair bicycle", body)
			}
			search := baseURL + projectPath + "/search?q="
			enabled := tc.listed && !tc.wrongWidth
			if enabled {
				status := clitest.GetJSON[api.LocalEmbeddingsStatus](t, baseURL+"/api/v1/embeddings/local")
				require.Equal(t, provider.URL+"/v1", status.Endpoint)
				client, err := kataapi.New(baseURL)
				require.NoError(t, err)
				require.EventuallyWithT(t, func(c *assert.CollectT) { //nolint:kennlint // sleeptest: wait for both issues to be indexed
					health, err := client.Health(t.Context())
					if assert.NoError(c, err) && assert.NotNil(c, health.Embeddings) {
						assert.Equal(c, int64(2), health.Embeddings.Embedded)
					}
				}, 30*time.Second, 20*time.Millisecond)
				result := clitest.GetJSON[generated.SearchIssuesResponse](t, search+"puncture")
				require.Equal(t, "hybrid", result.Mode)
				require.Len(t, result.Results, 1)
				require.Equal(t, "Repair bicycle", result.Results[0].Issue.Title)
				require.Equal(t, []string{"semantic"}, result.Results[0].MatchedIn)
				provider.Close()
			}
			result := clitest.GetJSON[generated.SearchIssuesResponse](t, search+"bicycle")
			require.Equal(t, "lexical", result.Mode)
			require.Len(t, result.Results, 1)
			require.Equal(t, "Repair bicycle", result.Results[0].Issue.Title)
			mu.Lock()
			defer mu.Unlock()
			if enabled {
				require.NotNil(t, result.Degraded)
				require.True(t, *result.Degraded)
				require.ElementsMatch(t, []embedclient.Input{
					{Role: "document", Text: tc.documentPrefix + text[:embedding.RecipeSplitMaxRunes]},
					{Role: "document", Text: tc.documentPrefix + text[embedding.RecipeSplitMaxRunes-embedding.RecipeSplitOverlap:]},
					{Role: "document", Text: tc.documentPrefix + "Replace tube\n\nFlat tire"},
					{Role: "query", Text: tc.queryPrefix + "puncture"},
				}, inputs)
			} else {
				require.Empty(t, inputs)
			}
		})
	}
}

func TestLocalEmbeddingsTurnOffBeforeSetup(t *testing.T) {
	for _, tc := range []struct {
		name string
		job  *api.LocalEmbeddingsJob
	}{
		{name: "never configured"},
		{name: "failed setup", job: &api.LocalEmbeddingsJob{State: "failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.ClearLocalEmbeddingsEnv(t)
			clitest.SetupKataEnv(t)
			setup := &localEmbeddingsSetup{activate: acceptSearch, job: tc.job}
			require.NoError(t, setup.TurnOff(t.Context()))
			cfg, err := config.ReadSearchConfig()
			require.NoError(t, err)
			require.True(t, cfg.Embeddings.Off)
			status, err := setup.Status(t.Context())
			require.NoError(t, err)
			require.Nil(t, status.Job)
			require.ErrorIs(t, setup.TurnOff(t.Context()), httpd.ErrLocalEmbeddingsOff)
		})
	}
}

func TestLocalEmbeddingsTurnOff(t *testing.T) {
	for _, spoke := range []bool{false, true} {
		t.Run(fmt.Sprintf("spoke=%t", spoke), func(t *testing.T) {
			clitest.ClearLocalEmbeddingsEnv(t)
			home := clitest.SetupKataEnv(t)
			var bindings func(context.Context) ([]db.FederationBinding, error)
			var embeddings config.EmbeddingsConfig
			if spoke {
				bindings = func(context.Context) ([]db.FederationBinding, error) {
					return []db.FederationBinding{{Role: db.FederationRoleSpoke}}, nil
				}
			} else {
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[search.embeddings]\nbase_url = \"http://localhost:11434/v1\"\nmodel = \"example\"\n"), 0o600))
				cfg, err := config.ReadSearchConfig()
				require.NoError(t, err)
				embeddings = cfg.Embeddings
			}
			setup := &localEmbeddingsSetup{activate: acceptSearch, embeddings: embeddings, bindings: bindings}
			status, err := setup.Status(t.Context())
			require.NoError(t, err)
			require.True(t, status.CanTurnOff)
			if spoke {
				require.False(t, status.CanChange)
			}
			require.NoError(t, setup.TurnOff(t.Context()))
			status, err = setup.Status(t.Context())
			require.NoError(t, err)
			require.False(t, status.CanTurnOff)
			require.Nil(t, status.Job)
			require.True(t, status.CanChange)
			require.ErrorIs(t, setup.TurnOff(t.Context()), httpd.ErrLocalEmbeddingsOff)
			cfg, err := config.ReadSearchConfig()
			require.NoError(t, err)
			require.True(t, cfg.Embeddings.Off)
			if !spoke {
				data, err := os.ReadFile(filepath.Join(home, "config.toml")) //nolint:gosec // G304: test configuration under a temporary home.
				require.NoError(t, err)
				saved, err := config.ParseSearchFile(data)
				require.NoError(t, err)
				require.True(t, saved.Embeddings.Off)
				require.Equal(t, "http://localhost:11434/v1", saved.Embeddings.BaseURL)
				require.Equal(t, "example", saved.Embeddings.Model)
			}
		})
	}
}

func TestLocalEmbeddingsDirectSpokeTurnOnAfterRestart(t *testing.T) {
	clitest.ClearLocalEmbeddingsEnv(t)
	home := clitest.SetupKataEnv(t)
	path := filepath.Join(home, "config.toml")
	bindings := func(context.Context) ([]db.FederationBinding, error) {
		return []db.FederationBinding{{Role: db.FederationRoleSpoke}}, nil
	}
	require.NoError(t, os.WriteFile(path, []byte("[search.embeddings]\noff = true\n"), 0o600))
	cfg, err := config.ReadSearchConfig()
	require.NoError(t, err)
	previous := localEmbeddingsEndpoint
	t.Cleanup(func() { localEmbeddingsEndpoint = previous })
	localEmbeddingsEndpoint = func(context.Context, embedlocal.Options) (string, error) {
		return "", errors.New("unexpected local model download")
	}
	var work func(context.Context)
	setup := &localEmbeddingsSetup{activate: acceptSearch, embeddings: cfg.Embeddings, bindings: bindings, start: func(run func(context.Context)) bool { work = run; return true }}
	require.NoError(t, setup.TurnOn(t.Context()))
	work(t.Context())
	require.Nil(t, setup.job)
	require.False(t, setup.embeddings.Off)
	cfg, err = config.ReadSearchConfig()
	require.NoError(t, err)
	require.False(t, cfg.Embeddings.Off)
	require.False(t, cfg.Embeddings.Enabled())
}

func TestLocalEmbeddingsOffChecksPgvector(t *testing.T) {
	for _, tc := range []struct {
		name, file         string
		env, shared, check bool
	}{
		{name: "hub only", file: "[search.embeddings]\noff = true\n"},
		{name: "saved local provider", file: "[search.embeddings]\noff = true\nlocal = true\n", check: true},
		{name: "saved provider", file: "[search.embeddings]\noff = true\nbase_url = \"http://localhost:11434/v1\"\nmodel = \"example\"\n", check: true},
		{name: "environment provider", file: "[search.embeddings]\noff = true\n", env: true, check: true},
		{name: "shared choice", file: "[search.embeddings]\noff = true\n", shared: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.ClearLocalEmbeddingsEnv(t)
			home := clitest.SetupKataEnv(t)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.file), 0o600))
			if tc.env {
				t.Setenv("KATA_SEARCH_EMBEDDINGS_BASE_URL", "http://localhost:11434/v1")
				t.Setenv("KATA_SEARCH_EMBEDDINGS_MODEL", "example")
			}
			if tc.shared {
				require.NoError(t, embedlocal.RecordChoice())
			}
			cfg, err := config.ReadSearchConfig()
			require.NoError(t, err)
			setup := &localEmbeddingsSetup{embeddings: cfg.Embeddings, bindings: func(context.Context) ([]db.FederationBinding, error) {
				return []db.FederationBinding{{Role: db.FederationRoleSpoke}}, nil
			}, vectorReady: func(context.Context) error { return errors.New("pgvector unavailable") }}
			failed, err := setup.checkVector(t.Context())
			if tc.check {
				require.Error(t, err)
				require.True(t, failed)
			} else {
				require.NoError(t, err)
				require.False(t, failed)
			}
		})
	}
}

func TestLocalEmbeddingsRestoreRejectsInvalidEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name, file string
		env        map[string]string
	}{
		{"invalid dimensions", "[search.embeddings]\noff = true\nbase_url = \"http://localhost:11434/v1\"\nmodel = \"example\"\n", map[string]string{"KATA_SEARCH_EMBEDDINGS_DIMS": "invalid"}},
		{"insecure endpoint", "[search.embeddings]\noff = true\n", map[string]string{"KATA_SEARCH_EMBEDDINGS_BASE_URL": "http://example.com/v1", "KATA_SEARCH_EMBEDDINGS_MODEL": "example"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.ClearLocalEmbeddingsEnv(t)
			home := clitest.SetupKataEnv(t)
			path := filepath.Join(home, "config.toml")
			original := []byte(tc.file)
			require.NoError(t, os.WriteFile(path, original, 0o600))
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			restarted := false
			_, err := enableLocalEmbeddings(t.Context(), localEmbeddingsRun{restart: func(_ context.Context, apply func() error) error { restarted = true; return apply() }})
			var configErr searchConfigError
			require.ErrorAs(t, err, &configErr)
			require.False(t, restarted)
			data, err := os.ReadFile(path) //nolint:gosec // Test configuration under a temporary home.
			require.NoError(t, err)
			require.Equal(t, original, data)
		})
	}
}

func TestLocalEmbeddingsSavedChangesNeedFileSetup(t *testing.T) {
	if !config.BuiltInAvailable() {
		t.Skip("no built-in server for this platform")
	}
	for _, tc := range []struct{ name, startup, saved string }{
		{"provider added", "", "base_url = 'http://127.0.0.1:1/v1'\nmodel = 'example'\ndims = 768\n"},
		{"built-in turned off", "local = true\n", "off = true\nlocal = true\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.ClearLocalEmbeddingsEnv(t)
			stubLocalEmbeddingsInstall(t)
			const section = "[search.embeddings]\n"
			startDaemonWithFederationConfig(t, section+tc.startup)
			path, err := config.DaemonConfigPath()
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, []byte(section+tc.saved), 0o600))
			index, err := enableRunningSearch(t.Context(), localEmbeddingsRun{notice: func(string) error { return nil }})
			require.NoError(t, err)
			require.Empty(t, index, "let file setup reconcile the saved provider")
		})
	}
}

func TestLocalEmbeddingsTurnOnSharedDownload(t *testing.T) {
	clitest.ClearLocalEmbeddingsEnv(t)
	home := clitest.SetupKataEnv(t)
	var work func(context.Context)
	setup := &localEmbeddingsSetup{activate: acceptSearch, start: func(f func(context.Context)) bool { work = f; return true }}
	require.NoError(t, embedlocal.RecordChoice())
	var notice string
	run := localEmbeddingsRun{dsn: "kata.db", notice: func(message string) error { notice = message; return nil }}
	_, err := run.runningSearchIndex(t.Context(), 35_000_000)
	require.NoError(t, err)
	assert.Contains(t, notice, "Download about 35 MB")

	oldInstall := localEmbeddingsInstall
	t.Cleanup(func() { localEmbeddingsInstall = oldInstall })
	localEmbeddingsInstall = func(_ context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		opts.Progress(10, 35)
		return embedlocal.Installation{}, syscall.ENOSPC
	}
	require.NoError(t, setup.TurnOn(t.Context()))
	work(t.Context())
	require.NotNil(t, setup.job)
	require.Equal(t, "failed", setup.job.State)
	require.EqualValues(t, 10, setup.job.Downloaded)
	require.Contains(t, setup.job.Error, "Not enough disk space")
	require.NoFileExists(t, filepath.Join(home, "config.toml"))
}

func TestLocalEmbeddingsTurnOnFollowsSharedServer(t *testing.T) {
	clitest.ClearLocalEmbeddingsEnv(t)
	baseURL := startDaemonWithFederationConfig(t, "# No provider selected here.\n")
	client, err := kataapi.New(baseURL)
	require.NoError(t, err)
	for i, model := range []string{"server-a", "server-b"} {
		if i > 0 {
			response, err := client.TurnOffLocalEmbeddingsWithResponse(t.Context())
			require.NoError(t, err)
			require.NotNil(t, response.JSON202)
			require.True(t, response.JSON202.CanChange)
		}
		server, _, err := embedlocal.ReadServer()
		require.NoError(t, err)
		server.URL, server.Model, server.Dimensions, server.Apps = "http://127.0.0.1:12345/v1", model, 4, []string{"kata"}
		require.NoError(t, embedlocal.RecordServer(t.Context(), server))
		var notice string
		if i == 0 {
			postgres := localEmbeddingsRun{dsn: "postgres://localhost/example", notice: func(message string) error { notice = message; return nil }}
			index, err := postgres.runningSearchIndex(t.Context(), 35_000_000)
			require.NoError(t, err)
			require.Equal(t, "new", index)
			require.NotEmpty(t, notice)
		}
		out, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "local-embeddings", "--yes")
		require.NoError(t, err)
		require.NotContains(t, stderr, "Download")
		require.Contains(t, out, "Embeddings configured, index "+[]string{"new", "kept"}[i])
		status := clitest.GetJSON[api.LocalEmbeddingsStatus](t, baseURL+"/api/v1/embeddings/local")
		require.Equal(t, model, status.Model)
		require.Equal(t, server.URL, status.Endpoint)
		cfg, err := config.ReadSearchConfig()
		require.NoError(t, err)
		require.False(t, cfg.Embeddings.HasProvider())
		require.False(t, cfg.Embeddings.Off)
	}
}

func TestLocalEmbeddingsCommandRestoresRunningIndex(t *testing.T) {
	clitest.ClearLocalEmbeddingsEnv(t)
	startDaemonWithFederationConfig(t, "[search.embeddings]\noff = true\nbase_url = 'http://127.0.0.1:1/v1'\nmodel = 'example'\n")
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "local-embeddings", "--json")
	require.NoError(t, err)
	var result struct{ Index string }
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	require.Equal(t, "kept", result.Index)
}

func TestLocalEmbeddingsTurnOnRestoresChoice(t *testing.T) {
	for _, choice := range []string{"saved", "environment", "server", "recorded", "postgres", "install"} {
		t.Run(choice, func(t *testing.T) {
			clitest.ClearLocalEmbeddingsEnv(t)
			home := clitest.SetupKataEnv(t)
			input := "[search.embeddings]\noff = true\n"
			if choice == "saved" {
				input += "base_url = \"http://localhost:11434/v1\"\nmodel = \"example\"\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(input), 0o600))
			if choice == "environment" {
				t.Setenv("KATA_SEARCH_EMBEDDINGS_BASE_URL", "http://127.0.0.1:12345/v1")
				t.Setenv("KATA_SEARCH_EMBEDDINGS_MODEL", "environment")
			}
			if choice == "server" {
				require.NoError(t, embedlocal.RecordServer(t.Context(), embedlocal.Server{URL: "http://127.0.0.1:12345/v1", Model: "shared", Dimensions: 4, Apps: []string{"kata"}}))
			}
			if choice == "recorded" || choice == "postgres" {
				require.NoError(t, embedlocal.RecordChoice())
			}
			run := localEmbeddingsRun{restart: func(_ context.Context, apply func() error) error { return apply() }}
			var setupReached error
			if choice == "postgres" {
				run.dsn = "postgres://localhost/example"
				stubLocalEmbeddingsInstall(t)
				oldEndpoint := localEmbeddingsEndpoint
				t.Cleanup(func() { localEmbeddingsEndpoint = oldEndpoint })
				setupReached = errors.New("setup reached")
				localEmbeddingsEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "", setupReached }
			}
			if choice == "install" {
				oldEndpoint, oldInstall := localEmbeddingsEndpoint, localEmbeddingsInstall
				t.Cleanup(func() { localEmbeddingsEndpoint, localEmbeddingsInstall = oldEndpoint, oldInstall })
				localEmbeddingsEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
					if opts.Executable == "" {
						return "", embedlocal.ErrNotFound
					}
					return "http://127.0.0.1:12345/v1", nil
				}
				localEmbeddingsInstall = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
					_, err := opts.Confirm(ctx, 0)
					return embedlocal.Installation{Executable: "/example/kennembed"}, err
				}
				run.confirm = func(context.Context, int64) (bool, error) { return true, nil }
				run.notice = func(string) error { return nil }
			}
			result, err := enableLocalEmbeddings(t.Context(), run)
			if choice == "postgres" {
				require.ErrorIs(t, err, setupReached)
				return
			}
			require.NoError(t, err)
			if choice == "install" {
				require.NotEqual(t, "kept", result)
			} else {
				require.Equal(t, "kept", result)
			}
			cfg, err := config.ReadSearchConfig()
			require.NoError(t, err)
			require.False(t, cfg.Embeddings.Off)
			if choice == "saved" {
				require.Equal(t, "http://localhost:11434/v1", cfg.Embeddings.BaseURL)
				require.Equal(t, "example", cfg.Embeddings.Model)
			}
			if choice == "install" {
				require.True(t, cfg.Embeddings.Enabled())
			}
		})
	}
}
