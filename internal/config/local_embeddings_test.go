package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kit/embedlocal"
)

func TestLocalEmbeddingsConfig(t *testing.T) {
	clearEmbeddingEnv(t)
	const invalidLocal = "search.embeddings: local requires a supported built-in model and its width (Nomic also supports smaller requested widths)"
	for _, tt := range []struct {
		name, text, wantError, wantModel, wantURL string
		wantLocal, wantBuiltIn                    bool
		wantDims                                  int
		env                                       map[string]string
	}{
		{name: "enabled", text: "local = true", wantModel: embedlocal.Granite30MModel, wantLocal: true, wantBuiltIn: true, wantDims: 384},
		{name: "configured server", text: "local = true", wantModel: "mxbai-embed-large", wantURL: "http://127.0.0.1:11434/v1", env: map[string]string{"KATA_SEARCH_EMBEDDINGS_BASE_URL": "http://127.0.0.1:11434/v1", "KATA_SEARCH_EMBEDDINGS_MODEL": "mxbai-embed-large"}},
		{name: "Ollama without model", text: "base_url = 'http://localhost:11434/v1'", wantError: "search.embeddings: base_url and model must both be set or both omitted"},
		{name: "wrong model", text: "local = true\nmodel = 'mxbai-embed-large'", wantError: invalidLocal},
		{name: "too wide", text: "local = true\ndims = 769", wantError: invalidLocal},
		{name: "smaller width requested", text: "local = true\ndims = 512\nrequest_dimensions = true", wantModel: "nomic-embed-text", wantLocal: true, wantDims: 512},
		{name: "smaller width omitted", text: "local = true\ndims = 512", wantError: invalidLocal},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for key, value := range tt.env {
				t.Setenv(key, value)
			}
			cfg, err := config.ParseSearchConfig([]byte("[search.embeddings]\n" + tt.text + "\n"))
			if tt.wantError != "" {
				require.EqualError(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
			require.True(t, cfg.Embeddings.Enabled())
			require.Equal(t, tt.wantLocal, cfg.Embeddings.UsesLocal())
			require.Equal(t, tt.wantURL, cfg.Embeddings.BaseURL)
			require.Equal(t, tt.wantModel, cfg.Embeddings.Model)
			require.Equal(t, tt.wantDims, cfg.Embeddings.Dims)
			require.Equal(t, tt.wantBuiltIn, cfg.Embeddings.BuiltInDefault)
		})
	}
}

func TestStockOllama(t *testing.T) {
	clearEmbeddingEnv(t)
	const local = "http://127.0.0.1:11434/v1"
	old := config.BuiltInAvailable
	t.Cleanup(func() { config.BuiltInAvailable = old })
	for _, tc := range []struct {
		name, url, extra       string
		env, unsupported, move bool
	}{
		{name: "loopback", url: local, move: true},
		{name: "localhost", url: "http://localhost:11434/v1", move: true},
		{name: "port", url: "http://localhost:11435/v1"},
		{name: "host", url: "http://127.0.0.2:11434/v1"},
		{name: "query prefix", url: local, extra: "query_prefix='custom'"},
		{name: "key", url: local, extra: "api_key='custom'"},
		{name: "file", url: local, extra: "api_key_file='/example/key'"},
		{name: "variable", url: local, extra: "api_key_env='EXAMPLE_KEY'"},
		{name: "environment", url: local, env: true},
		{name: "unsupported", url: local, unsupported: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config.BuiltInAvailable = func() bool { return !tc.unsupported }
			if tc.env {
				t.Setenv("KATA_SEARCH_EMBEDDINGS_BASE_URL", tc.url)
			}
			cfg, err := config.ParseSearchConfig([]byte("[search.embeddings]\nmodel='nomic-embed-text'\ndims=768\nbase_url='" + tc.url + "'\n" + tc.extra))
			require.NoError(t, err)
			require.Equal(t, tc.move, cfg.Embeddings.BuiltInDefault)
			require.Equal(t, tc.move, cfg.Embeddings.UsesLocal())
			if tc.move {
				require.Empty(t, cfg.Embeddings.BaseURL)
				require.Equal(t, embedlocal.Granite30MModel, cfg.Embeddings.Model)
			} else {
				require.Equal(t, tc.url, cfg.Embeddings.BaseURL)
			}
		})
	}
}

func TestLocalModelSelections(t *testing.T) {
	for _, tc := range []struct {
		name, text, envModel, envDims, model string
		dims                                 int
		invalid                              bool
	}{
		{name: "prefix", text: "document_prefix='custom'", model: "nomic-embed-text"},
		{name: "salt", text: "fingerprint_salt='custom'", model: "nomic-embed-text"},
		{name: "context", text: "model_context_tokens=512", model: "nomic-embed-text"},
		{name: "batch tokens", text: "max_batch_tokens=1000", model: "nomic-embed-text"},
		{name: "batch size", text: "batch_size=16", model: "nomic-embed-text"},
		{name: "timeout", text: "timeout_seconds=42", model: "nomic-embed-text"},
		{name: "environment model", envModel: "nomic-embed-text", model: "nomic-embed-text"},
		{name: "environment width", envDims: "768", model: "nomic-embed-text", dims: 768},
		{name: "granite", text: "model='" + embedlocal.Granite30MModel + "'\ndims=384", model: embedlocal.Granite30MModel, dims: 384},
		{name: "granite wrong width", text: "model='" + embedlocal.Granite30MModel + "'\ndims=256\nrequest_dimensions=true", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KATA_SEARCH_EMBEDDINGS_MODEL", tc.envModel)
			t.Setenv("KATA_SEARCH_EMBEDDINGS_DIMS", tc.envDims)
			cfg, err := config.ParseSearchConfig([]byte("[search.embeddings]\nlocal=true\n" + tc.text))
			if tc.invalid {
				require.EqualError(t, err, "search.embeddings: local requires a supported built-in model and its width (Nomic also supports smaller requested widths)")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.model, cfg.Embeddings.Model)
			require.Equal(t, tc.dims, cfg.Embeddings.Dims)
			require.False(t, cfg.Embeddings.BuiltInDefault)
		})
	}
}

func TestDaemonReadsStockLocalAsGranite(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[search.embeddings]\nlocal=true\nmodel='nomic-embed-text'\ndims=768\n"), 0o600))
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.True(t, cfg.Search.Embeddings.BuiltInDefault)
	require.Equal(t, embedlocal.Granite30MModel, cfg.Search.Embeddings.Model)
	require.Equal(t, 384, cfg.Search.Embeddings.Dims)
}
