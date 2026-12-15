package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kit/embedlocal"
)

func clearLocalEmbeddingsEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{"KATA_SEARCH_EMBEDDINGS_API", "KATA_SEARCH_EMBEDDINGS_BASE_URL", "KATA_SEARCH_EMBEDDINGS_MODEL", "KATA_SEARCH_EMBEDDINGS_DIMS", "KATA_SEARCH_EMBEDDINGS_API_KEY_FILE", "KATA_SEARCH_EMBEDDINGS_DOCUMENT_PREFIX", "KATA_SEARCH_EMBEDDINGS_DOCUMENT_SUFFIX", "KATA_SEARCH_EMBEDDINGS_QUERY_PREFIX", "KATA_SEARCH_EMBEDDINGS_QUERY_SUFFIX", "KATA_SEARCH_EMBEDDINGS_REQUEST_DIMENSIONS"} {
		t.Setenv(key, "")
	}
}

func TestLocalEmbeddingsConfig(t *testing.T) {
	clearLocalEmbeddingsEnv(t)
	const invalidLocal = "search.embeddings: local requires a supported built-in model and its width (Nomic also supports smaller requested widths)"
	for _, tt := range []struct {
		name, text, wantError, wantModel, wantURL string
		wantLocal, wantBuiltIn                    bool
		wantDims                                  int
		env                                       map[string]string
	}{
		{name: "enabled", text: "local = true", wantModel: embedlocal.Granite30MModel, wantLocal: true, wantBuiltIn: true, wantDims: 384},
		{name: "configured server", text: "local = true", wantModel: "mxbai-embed-large", wantURL: "http://127.0.0.1:11434/v1", env: map[string]string{"KATA_SEARCH_EMBEDDINGS_BASE_URL": "http://127.0.0.1:11434/v1", "KATA_SEARCH_EMBEDDINGS_MODEL": "mxbai-embed-large"}},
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

func TestLocalModelSelections(t *testing.T) {
	clearLocalEmbeddingsEnv(t)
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
		{name: "nemotron", text: "model='" + embedlocal.Nemotron35Embed8BModel + "'\ndims=4096", model: embedlocal.Nemotron35Embed8BModel, dims: 4096},
		{name: "nemotron off", text: "off=true\nmodel='" + embedlocal.Nemotron35Embed8BModel + "'\ndims=4096", model: embedlocal.Nemotron35Embed8BModel, dims: 4096},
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
