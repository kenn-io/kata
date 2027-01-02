package daemoncmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
)

func TestApplySharedEmbeddingChoice(t *testing.T) {
	clitest.ClearLocalEmbeddingsEnv(t)
	require.NoError(t, embedlocal.RecordChoice())
	off, err := ApplySharedEmbeddingChoice(t.Context(), config.EmbeddingsConfig{Off: true}, "kata.db")
	require.NoError(t, err)
	require.Equal(t, config.EmbeddingsConfig{Off: true}, off)
	cfg, err := config.ParseSearchConfig([]byte("[search.embeddings]\nbase_url='https://embeddings.example/v1'\nmodel='example-model'\ndims=1024\n"))
	require.NoError(t, err)
	got, err := ApplySharedEmbeddingChoice(t.Context(), cfg.Embeddings, "kata.db")
	require.NoError(t, err)
	require.Equal(t, cfg.Embeddings, got)
	cfg, err = config.ParseSearchConfig([]byte("[search.embeddings]\ndims=1024\ndocument_prefix='document prefix'\ndocument_suffix='document suffix'\nquery_prefix='query prefix'\nquery_suffix='query suffix'\nfingerprint_salt='salt'\nrequest_dimensions=true\n"))
	require.NoError(t, err)
	got, err = ApplySharedEmbeddingChoice(t.Context(), cfg.Embeddings, "kata.db")
	require.NoError(t, err)
	require.Equal(t, config.EmbeddingsConfig{Local: true, BuiltInDefault: true, Model: embedlocal.Granite30MModel, Dims: 384}, got)
	got, err = ApplySharedEmbeddingChoice(t.Context(), config.EmbeddingsConfig{}, "postgres://example.invalid/kata")
	require.NoError(t, err)
	require.Equal(t, config.EmbeddingsConfig{}, got)
	server := embedlocal.Server{URL: "http://127.0.0.1:12345/v1", Model: "shared-model", Dimensions: 4, Apps: []string{"kata"}}
	require.NoError(t, embedlocal.RecordServer(t.Context(), server))
	configured := config.EmbeddingsConfig{BaseURL: "https://example.com/v1", Model: "own"}
	got, err = ApplySharedEmbeddingChoice(t.Context(), configured, "kata.db")
	require.NoError(t, err)
	require.Equal(t, configured, got)
	got, err = ApplySharedEmbeddingChoice(t.Context(), config.EmbeddingsConfig{Model: "old", Dims: 768, DocumentPrefix: "old", APIKey: "old-key", BatchSize: 8, ModelContextTokens: 512, MaxBatchTokens: 1024, TimeoutSeconds: 30, TrustPrivateNetwork: true, Comments: true}, "kata.db")
	require.NoError(t, err)
	require.Equal(t, config.EmbeddingsConfig{API: embedconfig.APIKit, BaseURL: server.URL, Model: server.Model, Dims: server.Dimensions, BatchSize: 8, ModelContextTokens: 512, MaxBatchTokens: 1024, TimeoutSeconds: 30, TrustPrivateNetwork: true, Comments: true}, got)
}

func TestSharedModelChoice(t *testing.T) {
	for _, tc := range []struct {
		name, model                 string
		dims                        int
		batch, timeout              int
		queryPrefix, documentPrefix string
	}{
		{name: "nomic", model: embedlocal.TextModel, dims: 768, queryPrefix: "search_query: ", documentPrefix: "search_document: "},
		{name: "nemotron", model: embedlocal.Nemotron35Embed8BModel, dims: 4096, batch: 8, timeout: 300, queryPrefix: "query: ", documentPrefix: "passage: "},
		{name: "embeddinggemma", model: embedlocal.EmbeddingGemma300MModel, dims: 768, queryPrefix: "task: search result | query: ", documentPrefix: "title: none | text: "},
		{name: "nemotron 1b", model: embedlocal.Nemotron35Embed1BModel, dims: 2048, queryPrefix: "query: ", documentPrefix: "passage: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.ClearLocalEmbeddingsEnv(t)
			ctx := t.Context()
			server := embedlocal.Server{URL: "http://127.0.0.1:12345/v1", Model: tc.model, Dimensions: tc.dims, Apps: []string{"kata"}}
			require.NoError(t, embedlocal.RecordServer(ctx, server))
			got, err := ApplySharedEmbeddingChoice(ctx, config.EmbeddingsConfig{}, "kata.db")
			require.NoError(t, err)
			info, ok := embedlocal.TextInfoFor(tc.model)
			require.True(t, ok)
			require.Equal(t, info.QueryPrefix, got.QueryPrefix)
			require.Equal(t, info.DocumentPrefix, got.DocumentPrefix)
			require.Equal(t, config.EmbeddingsConfig{API: embedconfig.APIKit, BaseURL: server.URL, Model: server.Model, Dims: tc.dims, QueryPrefix: tc.queryPrefix, DocumentPrefix: tc.documentPrefix, BatchSize: tc.batch, TimeoutSeconds: tc.timeout}, got)
		})
	}
	t.Run("granite", func(t *testing.T) {
		clitest.ClearLocalEmbeddingsEnv(t)
		ctx := t.Context()
		granite := embedlocal.Server{URL: "http://127.0.0.1:12345/v1", Model: embedlocal.Granite30MModel, Dimensions: 384, Apps: []string{"kata"}}
		require.NoError(t, embedlocal.RecordServer(ctx, granite))
		got, err := ApplySharedEmbeddingChoice(ctx, config.EmbeddingsConfig{QueryPrefix: "old"}, "kata.db")
		require.NoError(t, err)
		require.Equal(t, config.EmbeddingsConfig{API: embedconfig.APIKit, BaseURL: granite.URL, Model: granite.Model, Dims: granite.Dimensions}, got)
	})

	t.Run("overrides", func(t *testing.T) {
		clitest.ClearLocalEmbeddingsEnv(t)
		ctx := t.Context()
		server := embedlocal.Server{
			URL: "http://127.0.0.1:12345/v1", Model: embedlocal.Nemotron35Embed8BModel,
			Dimensions: 4096, Apps: []string{"kata"},
		}
		require.NoError(t, embedlocal.RecordServer(ctx, server))
		overrides := config.EmbeddingsConfig{QueryPrefix: "find: ", DocumentSuffix: " old", QuerySuffix: " old", FingerprintSalt: "revision", BatchSize: 3, TimeoutSeconds: 90}
		got, err := ApplySharedEmbeddingChoice(ctx, overrides, "kata.db")
		require.NoError(t, err)
		require.Equal(t, "find: ", got.QueryPrefix)
		require.Equal(t, "passage: ", got.DocumentPrefix)
		require.Empty(t, got.DocumentSuffix)
		require.Empty(t, got.QuerySuffix)
		require.Equal(t, "revision", got.FingerprintSalt)
		require.Equal(t, 3, got.BatchSize)
		require.Equal(t, 90, got.TimeoutSeconds)
	})
}

func TestUnreadableSharedEmbeddingServerChoice(t *testing.T) {
	clitest.ClearLocalEmbeddingsEnv(t)
	home := clitest.SetupKataEnv(t)
	require.NoError(t, embedlocal.RecordChoice())
	path := filepath.Join(home, ".kenn", "embeddings", "search-by-meaning-server.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"future_access_rule":true}`), 0o600))

	current := config.EmbeddingsConfig{}
	got, err := ApplySharedEmbeddingChoice(t.Context(), current, "kata.db")
	require.ErrorContains(t, err, "decode embedding server")
	require.True(t, got.UsesLocal())
	require.Equal(t, embedlocal.Granite30MModel, got.Model)
	startup, err := preflightDaemonStartup(t.Context(), "", false, false)
	require.NoError(t, err)
	require.ErrorContains(t, startup.ChoiceErr, "decode embedding server")
	require.True(t, startup.Config.Search.Embeddings.UsesLocal())
	require.NoError(t, os.Remove(filepath.Join(home, ".kenn", "embeddings", "search-by-meaning")))
	got, err = ApplySharedEmbeddingChoice(t.Context(), current, "kata.db")
	require.ErrorContains(t, err, "decode embedding server")
	require.False(t, got.Enabled())

	run := localEmbeddingsRun{dsn: "kata.db", keepProvider: true, notice: func(string) error { return nil }}
	t.Run("running daemon", func(t *testing.T) {
		index, err := run.runningSearchIndex(t.Context(), 35_000_000)
		require.NoError(t, err)
		require.Equal(t, "new", index)
	})
	t.Run("built-in setup", func(t *testing.T) {
		oldInstall, oldAvailable := localEmbeddingsInstall, config.BuiltInAvailable
		t.Cleanup(func() { localEmbeddingsInstall, config.BuiltInAvailable = oldInstall, oldAvailable })
		config.BuiltInAvailable = func() bool { return true }
		reached := errors.New("installation reached")
		localEmbeddingsInstall = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
			return embedlocal.Installation{}, reached
		}
		_, err := enableLocalEmbeddings(t.Context(), run)
		require.ErrorIs(t, err, reached)
	})
}

func TestLocalEmbeddingsSetup(t *testing.T) {
	t.Run("recorded", func(t *testing.T) {
		clitest.ClearLocalEmbeddingsEnv(t)
		home := clitest.SetupKataEnv(t)
		t.Setenv("KATA_HOME", home)
		t.Setenv("KATA_DB", filepath.Join(home, "kata.db"))
		t.Setenv("KATA_SERVER", "")
		oldEndpoint, oldInstall := localEmbeddingsEndpoint, localEmbeddingsInstall
		t.Cleanup(func() { localEmbeddingsEndpoint, localEmbeddingsInstall = oldEndpoint, oldInstall })
		old := config.BuiltInAvailable
		t.Cleanup(func() { config.BuiltInAvailable = old })
		config.BuiltInAvailable = func() bool { return true }
		installed := false
		localEmbeddingsEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
			if !opts.SkipOllama {
				return "http://127.0.0.1:11434/v1", nil
			}
			if !installed {
				return "", embedlocal.ErrNotFound
			}
			return "http://127.0.0.1:12345/v1", nil
		}
		localEmbeddingsInstall = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
			yes, err := opts.Confirm(ctx, 290_000_000)
			require.NoError(t, err)
			require.True(t, yes)
			installed = true
			return embedlocal.Installation{Executable: "/example/kennembed"}, nil
		}
		clitest.StubIsTTY(t, false)
		out, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "local-embeddings")
		require.NoError(t, err, stderr)
		require.Contains(t, stderr, "290")
		require.Contains(t, out, "kata health --json")
		cfg, err := config.ReadSearchConfig()
		require.NoError(t, err)
		require.True(t, cfg.Embeddings.Local)
		chosen, err := embedlocal.ChoiceRecorded()
		require.NoError(t, err)
		require.True(t, chosen)
	})
	t.Run("marker write failure", func(t *testing.T) {
		clitest.SetupKataEnv(t)
		home := clitest.ClearLocalEmbeddingsEnv(t)
		t.Setenv("KATA_SERVER", "")
		stubLocalEmbeddingsInstall(t)
		oldEndpoint := localEmbeddingsEndpoint
		t.Cleanup(func() { localEmbeddingsEndpoint = oldEndpoint })
		localEmbeddingsEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
			if opts.Executable == "" {
				return "", embedlocal.ErrNotFound
			}
			return "http://127.0.0.1:12345/v1", nil
		}
		marker := filepath.Join(home, ".kenn", "embeddings", "search-by-meaning")
		require.NoError(t, os.MkdirAll(marker, 0o700))
		var logs bytes.Buffer
		original := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
		t.Cleanup(func() { slog.SetDefault(original) })
		_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "local-embeddings", "--yes")
		require.NoError(t, err)
		require.Contains(t, logs.String(), "could not confirm that the shared search by meaning choice was saved")
		require.Contains(t, logs.String(), "record search by meaning choice")
		cfg, err := config.ReadSearchConfig()
		require.NoError(t, err)
		require.True(t, cfg.Embeddings.Local)
	})
}

func TestLocalEmbeddingsSetupRefusesBeforeInstall(t *testing.T) {
	clitest.ClearLocalEmbeddingsEnv(t)
	for _, scenario := range []string{"environment override", "dangling symlink"} {
		t.Run(scenario, func(t *testing.T) {
			home := clitest.SetupKataEnv(t)
			t.Setenv("KATA_SERVER", "")
			t.Setenv("KATA_SEARCH_EMBEDDINGS_BASE_URL", "")
			oldEndpoint, oldInstall := localEmbeddingsEndpoint, localEmbeddingsInstall
			t.Cleanup(func() { localEmbeddingsEndpoint, localEmbeddingsInstall = oldEndpoint, oldInstall })
			localEmbeddingsEndpoint = func(context.Context, embedlocal.Options) (string, error) {
				t.Fatal("setup refusal must precede server discovery")
				return "", nil
			}
			localEmbeddingsInstall = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
				t.Fatal("setup refusal must precede installation")
				return embedlocal.Installation{}, nil
			}
			original := []byte("# untouched\n")
			path := filepath.Join(home, "config.toml")
			if scenario == "dangling symlink" {
				if err := os.Symlink("provider.toml", path); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			} else {
				t.Setenv("KATA_SEARCH_EMBEDDINGS_BASE_URL", "http://127.0.0.1:11434/v1")
				t.Setenv("KATA_SEARCH_EMBEDDINGS_MODEL", "nomic-embed-text")
				require.NoError(t, os.WriteFile(path, original, 0600))
			}
			_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "local-embeddings", "--yes")
			if scenario == "dangling symlink" {
				require.ErrorContains(t, err, "symlink")
				link, err := os.Readlink(path)
				require.NoError(t, err)
				require.Equal(t, "provider.toml", link)
				_, err = os.Stat(filepath.Join(home, "provider.toml"))
				require.ErrorIs(t, err, os.ErrNotExist)
				return
			}
			require.ErrorContains(t, err, "KATA_SEARCH_EMBEDDINGS_BASE_URL")
			got, err := os.ReadFile(path) // #nosec G304 -- path is derived from KATA_HOME or a test fixture
			require.NoError(t, err)
			require.Equal(t, original, got)
		})
	}
}

func TestLocalEmbeddingsFreshOllama(t *testing.T) {
	old := config.BuiltInAvailable
	t.Cleanup(func() { config.BuiltInAvailable = old })
	config.BuiltInAvailable = func() bool { return false }
	clitest.ClearLocalEmbeddingsEnv(t)
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	oldEndpoint, oldInstall := localEmbeddingsEndpoint, localEmbeddingsInstall
	t.Cleanup(func() { localEmbeddingsEndpoint, localEmbeddingsInstall = oldEndpoint, oldInstall })
	installs := 0
	localEmbeddingsInstall = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
		installs++
		return embedlocal.Installation{Executable: "/example/kennembed"}, nil
	}
	localEmbeddingsEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
		if !opts.SkipOllama {
			return "http://127.0.0.1:11434/v1", nil
		}
		if opts.Executable == "" {
			return "", embedlocal.ErrNotFound
		}
		return "http://127.0.0.1:12345/v1", nil
	}
	_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "local-embeddings", "--yes")
	require.NoError(t, err)
	require.Zero(t, installs)
	cfg, err := config.ReadSearchConfig()
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:11434/v1", cfg.Embeddings.BaseURL)
	require.Equal(t, "nomic-embed-text", cfg.Embeddings.Model)
	require.False(t, cfg.Embeddings.Local)
	chosen, err := embedlocal.ChoiceRecorded()
	require.NoError(t, err)
	require.False(t, chosen)
}

func TestLocalEmbeddingsSetupRefusesChangedConfig(t *testing.T) {
	clitest.ClearLocalEmbeddingsEnv(t)
	for _, tc := range []struct {
		name     string
		original string
		exists   bool
		edited   string
	}{
		{name: "edited", exists: true, original: "[daemon]\nport = 8888\n", edited: "[daemon]\nport = 9999\n"},
		{name: "created empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := clitest.SetupKataEnv(t)
			t.Setenv("KATA_SERVER", "")
			path := filepath.Join(home, "config.toml")
			if tc.exists {
				require.NoError(t, os.WriteFile(path, []byte(tc.original), 0600))
			}
			oldEndpoint, oldInstall := localEmbeddingsEndpoint, localEmbeddingsInstall
			t.Cleanup(func() { localEmbeddingsEndpoint, localEmbeddingsInstall = oldEndpoint, oldInstall })
			installed := false
			localEmbeddingsEndpoint = func(context.Context, embedlocal.Options) (string, error) {
				if !installed {
					return "", embedlocal.ErrNotFound
				}
				return "http://127.0.0.1:12345/v1", nil
			}
			localEmbeddingsInstall = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
				yes, err := opts.Confirm(ctx, 290_000_000)
				require.NoError(t, err)
				require.True(t, yes)
				require.NoError(t, os.WriteFile(path, []byte(tc.edited), 0600))
				installed = true
				return embedlocal.Installation{Executable: "/example/kennembed"}, nil
			}
			out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "local-embeddings", "--yes")
			require.Empty(t, out)
			got, readErr := os.ReadFile(path) // #nosec G304 -- path is derived from a test fixture
			require.NoError(t, readErr)
			require.Equal(t, tc.edited, string(got))
			require.ErrorContains(t, err, "changed")
		})
	}
}

func TestLocalEmbeddingsDaemonDownloadConsent(t *testing.T) {
	for _, tc := range []struct {
		name     string
		chosen   bool
		postgres bool
		stock    bool
		fallback bool
	}{
		{name: "no choice"}, {name: "recorded choice", chosen: true}, {name: "postgres recorded choice", chosen: true, postgres: true}, {name: "saved stock", stock: true}, {name: "postgres saved stock", stock: true, postgres: true}, {name: "built-in Nomic fallback without choice", fallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.ClearLocalEmbeddingsEnv(t)
			home := clitest.SetupKataEnv(t)
			if tc.chosen {
				require.NoError(t, embedlocal.RecordChoice())
			}
			oldEndpoint, oldInstall := localEmbeddingsEndpoint, localEmbeddingsInstall
			t.Cleanup(func() { localEmbeddingsEndpoint, localEmbeddingsInstall = oldEndpoint, oldInstall })
			localEmbeddingsEndpoint = func(context.Context, embedlocal.Options) (string, error) {
				return "", embedlocal.ErrNotFound
			}
			localEmbeddingsInstall = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
				approved, err := opts.Confirm(ctx, 290_000_000)
				require.Equal(t, tc.stock || tc.fallback || tc.chosen && !tc.postgres, approved)
				if err != nil {
					return embedlocal.Installation{}, err
				}
				return embedlocal.Installation{}, errors.New("installation reached")
			}
			text := "[search.embeddings]\nlocal = true\nmodel = 'nomic-embed-text'\ndims = 768\n"
			if !tc.stock {
				text += "batch_size = 16\n"
			}
			cfg, err := config.ParseSearchConfig([]byte(text))
			require.NoError(t, err)
			if tc.fallback {
				cfg.Embeddings.BuiltInDefault = true
				cfg.Embeddings.Model = "nomic-embed-text"
			}
			dsn := filepath.Join(home, "kata.db")
			if tc.postgres {
				dsn = "postgres://example.invalid/kata"
			}
			client, _, err := PreflightEmbeddingStartup(cfg.Embeddings, dsn)
			require.NoError(t, err)
			_, err = client.Embed(t.Context(), []string{"x"})
			if tc.stock || tc.fallback || tc.chosen && !tc.postgres {
				require.ErrorContains(t, err, "installation reached")
			} else {
				require.ErrorContains(t, err, "kata daemon local-embeddings")
			}
		})
	}
}

func TestLocalEmbeddingsSwitchRecipe(t *testing.T) {
	clitest.ClearLocalEmbeddingsEnv(t)
	for _, tt := range []struct {
		name, recipe, index string
		symlink             bool
	}{
		{name: "Nomic", recipe: "model='nomic-embed-text'\ndims=768\ndocument_prefix='search_document: '\nquery_prefix='search_query: '\n", index: "kept"},
		{name: "external revision", recipe: "model='nomic-embed-text'\ndims=768\nfingerprint_salt='changed-nomic-weights'\n", index: "rebuilt"},
		{name: "symlink", recipe: "model='nomic-embed-text'\ndims=768\n", index: "kept", symlink: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := clitest.SetupKataEnv(t)
			stubLocalEmbeddingsInstall(t)
			t.Setenv("KATA_SERVER", "")
			path := filepath.Join(home, "config.toml")
			target := path
			if tt.symlink {
				target = filepath.Join(home, "provider.toml")
				if err := os.Symlink("provider.toml", path); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			}
			original := "[search.embeddings]\nbase_url='http://127.0.0.1:11434/v1'\n" + tt.recipe
			require.NoError(t, os.WriteFile(target, []byte(original), 0640)) // #nosec G306 -- fixture exercises preservation of an existing mode
			before, err := os.Stat(target)
			require.NoError(t, err)
			oldEndpoint := localEmbeddingsEndpoint
			localEmbeddingsEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
				require.True(t, opts.SkipOllama)
				return "http://127.0.0.1:12345/v1", nil
			}
			t.Cleanup(func() { localEmbeddingsEndpoint = oldEndpoint })
			out, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "local-embeddings", "--yes")
			require.NoError(t, err, out+stderr)
			require.Contains(t, stderr, "index will be "+tt.index)
			info, err := os.Stat(target)
			require.NoError(t, err)
			require.Equal(t, before.Mode().Perm(), info.Mode().Perm())
			if tt.symlink {
				link, err := os.Readlink(path)
				require.NoError(t, err)
				require.Equal(t, "provider.toml", link)
			}
		})
	}
}

func TestLocalEmbeddingsRebuildRefusal(t *testing.T) {
	clitest.ClearLocalEmbeddingsEnv(t)
	clitest.StubIsTTY(t, false)
	for _, installed := range []bool{false, true} {
		t.Run(fmt.Sprintf("installed=%t", installed), func(t *testing.T) {
			home := clitest.SetupKataEnv(t)
			t.Setenv("KATA_SERVER", "")
			path := filepath.Join(home, "config.toml")
			original := []byte("[search.embeddings]\nbase_url = 'http://127.0.0.1:11434/v1'\nmodel = 'mxbai-embed-large'\n")
			require.NoError(t, os.WriteFile(path, original, 0600))
			oldEndpoint, oldInstall := localEmbeddingsEndpoint, localEmbeddingsInstall
			t.Cleanup(func() { localEmbeddingsEndpoint, localEmbeddingsInstall = oldEndpoint, oldInstall })
			starts := 0
			localEmbeddingsEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
				if opts.Executable == "" {
					return "", embedlocal.ErrNotFound
				}
				starts++
				return "http://127.0.0.1:12345/v1", nil
			}
			localEmbeddingsInstall = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
				if !installed {
					approved, err := opts.Confirm(ctx, 290_000_000)
					require.False(t, approved)
					return embedlocal.Installation{}, err
				}
				return embedlocal.Installation{Executable: "/example/kennembed"}, nil
			}
			_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "local-embeddings")
			require.ErrorContains(t, err, "no TTY")
			require.Zero(t, starts, "server must not start before the switch is approved")
			require.Contains(t, stderr, "index will be rebuilt")
			require.Contains(t, stderr, "Daemons sharing embeddings need the same model and settings before reusing them.")
			got, err := os.ReadFile(path) // #nosec G304 -- path is derived from KATA_HOME or a test fixture
			require.NoError(t, err)
			require.Equal(t, original, got)
		})
	}
}

func TestLocalEmbeddingsRestartRollback(t *testing.T) {
	clitest.ClearLocalEmbeddingsEnv(t)
	for _, scenario := range []string{"existing symlink", "new", "concurrent edit", "unsupported daemon", "older managed daemon"} {
		t.Run(scenario, func(t *testing.T) {
			home := clitest.SetupKataEnv(t)
			stubLocalEmbeddingsInstall(t)
			t.Setenv("KATA_SERVER", "")
			path := filepath.Join(home, "config.toml")
			original := []byte("# original\n[search.embeddings]\nbase_url = 'http://127.0.0.1:11434/v1'\nmodel = 'nomic-embed-text'\n")
			if scenario != "new" && scenario != "unsupported daemon" {
				target := path
				if scenario == "existing symlink" {
					target = filepath.Join(home, "provider.toml")
					if err := os.Symlink("provider.toml", path); err != nil {
						t.Skipf("symlink unavailable: %v", err)
					}
				}
				require.NoError(t, os.WriteFile(target, original, 0600))
			}
			ns, err := daemonruntime.NewNamespace()
			require.NoError(t, err)
			require.NoError(t, ns.EnsureDirs())
			identity, ok := kitdaemon.ReadProcessIdentity(os.Getpid())
			require.True(t, ok)
			// Provider switches and older daemons still need the restart path.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/ping" {
					_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":"1","pid":%d}`, os.Getpid())
					return
				}
				if scenario == "older managed daemon" {
					if r.Method == http.MethodPost {
						w.WriteHeader(http.StatusAccepted)
						_, _ = io.WriteString(w, `{"provider":"none","job":{"state":"restart"}}`)
					} else {
						_, _ = io.WriteString(w, `{"provider":"none"}`)
					}
					return
				}
				_, _ = io.WriteString(w, `{"provider":"other","download_bytes":0,"ollama_available":false,"can_change":false}`)
			}))
			t.Cleanup(server.Close)
			record := kitdaemon.RuntimeRecord{PID: os.Getpid(), ProcessIdentityV2: identity, StartedAt: time.Now(), Network: "tcp", Address: server.Listener.Addr().String()}
			if scenario == "older managed daemon" {
				record.Metadata = map[string]string{daemonruntime.RuntimeSocketActivationKey: "systemd"}
			} else if scenario != "unsupported daemon" {
				record.Metadata = map[string]string{daemonruntime.RuntimeRestartExecutableKey: "1"}
			}
			_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(record)
			require.NoError(t, err)
			oldEndpoint := localEmbeddingsEndpoint
			t.Cleanup(func() { localEmbeddingsEndpoint = oldEndpoint })
			localEmbeddingsEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "http://127.0.0.1:12345/v1", nil }
			edited := []byte("# edited while restart failed\n")
			stubDaemonExecutable(t, func() (string, error) {
				if scenario == "unsupported daemon" {
					t.Fatal("unsupported daemon must be refused before resolving a replacement")
				}
				if scenario == "concurrent edit" {
					require.NoError(t, os.WriteFile(path, edited, 0600))
				}
				return "", errors.New("replacement unavailable")
			})
			out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "local-embeddings", "--yes")
			if scenario == "older managed daemon" {
				requireActivationManagerRefusal(t, err, "systemd")
				return
			}
			if scenario == "unsupported daemon" {
				require.ErrorContains(t, err, "is from an older kata release")
				_, err = os.Stat(path)
				require.ErrorIs(t, err, os.ErrNotExist)
				return
			}
			require.ErrorContains(t, err, "cannot resolve the installed restart executable")
			require.Empty(t, out)
			chosen, choiceErr := embedlocal.ChoiceRecorded()
			require.NoError(t, choiceErr)
			require.False(t, chosen)
			got, readErr := os.ReadFile(path) // #nosec G304 -- test-owned configuration snapshot
			switch scenario {
			case "new":
				require.ErrorContains(t, err, "configuration restored")
				require.ErrorIs(t, readErr, os.ErrNotExist)
			case "concurrent edit":
				require.NoError(t, readErr)
				require.Equal(t, edited, got)
			default:
				require.ErrorContains(t, err, "configuration restored")
				require.NoError(t, readErr)
				require.Equal(t, original, got)
				link, err := os.Readlink(path)
				require.NoError(t, err)
				require.Equal(t, "provider.toml", link)
			}
		})
	}
}

func TestLocalEmbeddingsNamedServer(t *testing.T) {
	clitest.ClearLocalEmbeddingsEnv(t)
	t.Setenv("KATA_SEARCH_EMBEDDINGS_MODEL", "")
	home := clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	var probes atomic.Int32
	paths := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		select {
		case paths <- r.URL.Path:
		default:
		}
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[3,4]}]}`))
	}))
	t.Cleanup(srv.Close)
	server := embedlocal.Server{URL: srv.URL, Model: "example", Dimensions: 2, Apps: []string{"kata"}}
	require.NoError(t, embedlocal.RecordServer(t.Context(), server))
	path := filepath.Join(home, "config.toml")
	original := "[search.embeddings]\nbase_url='http://127.0.0.1:11434/v1'\nmodel='old'\ndims=768\napi_key='secret'\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0600))
	out, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "local-embeddings", "--server", srv.URL+"/", "--model", "example", "--dimension", "2", "--yes")
	require.NoError(t, err, out+stderr)
	require.Contains(t, out, "example")
	require.Contains(t, stderr, "index will be rebuilt")
	require.EqualValues(t, 1, probes.Load())
	require.Equal(t, "/embed", <-paths)
	data, err := os.ReadFile(path) // #nosec G304 -- path is in the test home
	require.NoError(t, err)
	require.Contains(t, string(data), `# api_key = "secret"`)
	parsed, err := config.ParseSearchFile(data)
	require.NoError(t, err)
	require.False(t, parsed.Embeddings.HasProvider())
	require.Empty(t, parsed.Embeddings.APIKey)
}

func TestLocalEmbeddingsNamedServerRefusals(t *testing.T) {
	for _, tc := range []struct{ scenario, message string }{
		{"disabled", "search embeddings are disabled"}, {"missing", "no shared embedding server"},
		{"url", "does not match"}, {"model", "does not match"}, {"dimension", "does not match"},
		{"unreachable", "probe shared embedding server"}, {"wrong width", "probe shared embedding server"},
		{"timeout", "probe shared embedding server"}, {"environment", "KATA_SEARCH_EMBEDDINGS_MODEL"},
		{"changed url", "shared embedding server changed"},
		{"changed model", "shared embedding server changed"}, {"changed dimension", "shared embedding server changed"},
		{"removed", "shared embedding server changed"},
	} {
		scenario := tc.scenario
		t.Run(scenario, func(t *testing.T) {
			clitest.ClearLocalEmbeddingsEnv(t)
			home := clitest.SetupKataEnv(t)
			t.Setenv("KATA_SERVER", "")
			body := `{"data":[{"index":0,"embedding":[3,4]}]}`
			if scenario == "wrong width" {
				body = `{"data":[{"index":0,"embedding":[3,4,5]}]}`
			}
			finished := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if scenario == "timeout" {
					_, _ = io.Copy(io.Discard, r.Body)
					select {
					case <-r.Context().Done():
					case <-finished:
					}
					return
				}
				_, _ = w.Write([]byte(body))
			}))
			t.Cleanup(srv.Close)
			t.Cleanup(func() { close(finished) })
			url := srv.URL
			if scenario == "unreachable" {
				srv.Close()
			}
			server := embedlocal.Server{URL: url, Model: "example", Dimensions: 2, Apps: []string{"kata"}}
			if scenario != "missing" {
				require.NoError(t, embedlocal.RecordServer(t.Context(), server))
			}
			path := filepath.Join(home, "config.toml")
			original := []byte("[search.embeddings]\nbase_url='http://127.0.0.1:11434/v1'\nmodel='old'\ndims=768\n")
			if scenario == "disabled" {
				original = append(original, []byte("off=true\n")...)
			}
			if scenario == "timeout" {
				original = append(original, []byte("timeout_seconds=1\n")...)
			}
			require.NoError(t, os.WriteFile(path, original, 0600))
			if scenario == "environment" {
				t.Setenv("KATA_SEARCH_EMBEDDINGS_MODEL", "other")
			}
			requested := server
			if scenario == "url" {
				requested.URL += "/other"
			}
			if scenario == "model" {
				requested.Model = "other"
			}
			if scenario == "dimension" {
				requested.Dimensions = 3
			}
			run := localEmbeddingsRun{server: &requested, dsn: "kata.db", notice: func(string) error { return nil }, confirm: func(context.Context, int64) (bool, error) { return scenario != "timeout", nil }, restart: func(context.Context, func() error) error {
				t.Fatal("refusal must precede restart")
				return nil
			}}
			if strings.HasPrefix(scenario, "changed ") || scenario == "removed" {
				run.confirm = func(ctx context.Context, _ int64) (bool, error) {
					updated, _, err := embedlocal.ReadServer()
					require.NoError(t, err)
					switch scenario {
					case "changed url":
						updated.URL += "/other"
					case "changed model":
						updated.Model = "other"
					case "changed dimension":
						updated.Dimensions = 3
					case "removed":
						updated.Apps = nil
					}
					require.NoError(t, embedlocal.RecordServer(ctx, updated))
					return true, nil
				}
			}
			ctx := t.Context()
			if scenario == "timeout" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
			}
			_, err := enableLocalEmbeddings(ctx, run)
			require.ErrorContains(t, err, tc.message)
			if scenario == "timeout" {
				require.ErrorContains(t, err, "embed request timed out")
				require.NoError(t, ctx.Err())
			}
			got, readErr := os.ReadFile(path) // #nosec G304 -- path is in the test home
			require.NoError(t, readErr)
			require.Equal(t, original, got, strings.TrimSpace(err.Error()))
		})
	}
}
