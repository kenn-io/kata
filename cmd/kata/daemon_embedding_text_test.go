package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedlocal"
)

func TestSharedNemotronRoleInputs(t *testing.T) {
	clearLocalEmbeddingsEnv(t)
	setupKataEnv(t)
	const model = "maternion/Nemotron-3.5-Embed-8B-GGUF:Q4_K_M"
	var mu sync.Mutex
	var inputs []embedclient.Input
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model      string              `json:"model"`
			Dimensions int                 `json:"dimensions"`
			Inputs     []embedclient.Input `json:"inputs"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		assert.Equal(t, "/v1/embed", r.URL.Path)
		assert.Equal(t, model, req.Model)
		assert.Equal(t, 4096, req.Dimensions)
		mu.Lock()
		inputs = append(inputs, req.Inputs...)
		mu.Unlock()
		v := make([]float32, 4096)
		v[0] = 1
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"index": 0, "embedding": v}}})
	}))
	t.Cleanup(srv.Close)
	require.NoError(t, embedlocal.RecordServer(t.Context(), embedlocal.Server{
		URL: srv.URL + "/v1", Model: model, Dimensions: 4096, Apps: []string{"kata"},
	}))
	startup, err := preflightDaemonStartup(t.Context(), "", false, false)
	require.NoError(t, err)
	require.NoError(t, startup.ChoiceErr)
	client := startup.Embedder
	require.NotNil(t, client)
	_, err = client.Embed(t.Context(), []string{embedding.EmbedText("login", "expired")})
	require.NoError(t, err)
	_, err = client.EmbedQuery(t.Context(), []string{"login"})
	require.NoError(t, err)
	mu.Lock()
	got := inputs
	mu.Unlock()
	require.Equal(t, []embedclient.Input{
		{Role: "document", Text: "passage: login\n\nexpired"},
		{Role: "query", Text: "query: login"},
	}, got)

	old := startup.Config.Search.Embeddings
	old.DocumentPrefix, old.QueryPrefix = "", ""
	unprefixed, _, err := preflightEmbeddingStartup(old, startup.DBPath)
	require.NoError(t, err)
	require.NotEqual(t, unprefixed.Generation().Fingerprint(), client.Generation().Fingerprint())
}

func TestEmbeddingStartupForwardsLiteralTextControls(t *testing.T) {
	var inputs [][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input      []string `json:"input"`
			Dimensions *int     `json:"dimensions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if req.Dimensions == nil || *req.Dimensions != 768 {
			t.Errorf("dimensions = %v, want 768", req.Dimensions)
		}
		inputs = append(inputs, req.Input)
		v := make([]float32, 768)
		v[0] = 1
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"embedding": v}}})
	}))
	defer srv.Close()
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf(`
[search.embeddings]
base_url = %q
model = "example-model"
dims = 768
request_dimensions = true
document_prefix = "title: none | text: "
document_suffix = " document end "
query_prefix = "task: search result | query: "
query_suffix = " query end "
`, srv.URL)), 0o600))
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	c, _, err := preflightEmbeddingStartup(cfg.Search.Embeddings, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	_, err = c.EncodeFunc()(t.Context(), []string{embedding.EmbedText("login", "expired")})
	require.NoError(t, err)
	_, err = c.EmbedQuery(t.Context(), []string{"login"})
	require.NoError(t, err)
	require.Equal(t, [][]string{{"title: none | text: login\n\nexpired document end "}, {"task: search result | query: login query end "}}, inputs)
}
