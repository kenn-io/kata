package main

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kit/embedlocal"
)

// R7/R9: owners can export an exact preferred recipe from local configuration
// without document generation, daemon connectivity, or credential disclosure.
func TestFederationEmbeddingRecipeExport(t *testing.T) {
	clearLocalEmbeddingsEnv(t)
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	t.Cleanup(provider.Close)
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
	t.Setenv("KATA_SERVER", "https://unreachable.example")
	t.Setenv("KATA_DSN", "invalid://database")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[search.embeddings]\nbase_url = \""+provider.URL+"\"\nmodel = \"example-model\"\ndims = 2\napi_key = \"recipe-test-secret-never-export\"\n"+untrustedWebConfig), 0600))
	var output bytes.Buffer
	cmd := newFederationCmd()
	cmd.SilenceUsage = true
	cmd.SetOut(&output)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"embedding-recipe"})
	require.NoError(t, cmd.Execute())
	require.True(t, bytes.HasSuffix(output.Bytes(), []byte("\n")), "recipe JSON must terminate its text line")
	var recipe embedding.ArtifactIdentity
	require.NoError(t, json.Unmarshal(output.Bytes(), &recipe))
	require.Equal(t, "example-model", recipe.Model)
	require.Equal(t, 2, recipe.Dimensions)
	require.Equal(t, 2, recipe.RecipeVersion)
	require.Equal(t, 2000, recipe.SplitMaxRunes)
	require.Equal(t, 200, recipe.SplitOverlap)
	require.Equal(t, embedding.ArtifactFloat32Encoding, recipe.Encoding)
	require.Len(t, recipe.RecipeFingerprint, 64)
	require.Empty(t, recipe.ProjectUID)
	require.Empty(t, recipe.IssueUID)
	require.Empty(t, recipe.InputHash)
	require.Empty(t, recipe.ProducerInstanceUID)
	require.NotContains(t, output.String(), "recipe-test-secret-never-export")
	require.NotContains(t, output.String(), provider.URL)
	require.Zero(t, calls.Load())
	// The documented workflow embeds the exact stdout as the reserved recipe.
	// Validate with the actual strict metadata consumer, including nested keys.
	metadata, err := json.Marshal(map[string]any{db.ProjectEmbeddingMetadataKey: map[string]any{
		"producer_instance_uid": "00000000000000000000000002",
		"recipe":                jsontext.Value(output.Bytes()),
	}})
	require.NoError(t, err)
	producer, err := db.ProjectEmbeddingProducerFromMetadata(db.JSONBlob(metadata))
	require.NoError(t, err)
	require.Equal(t, recipe, producer.Recipe)
}

func TestFederationEmbeddingRecipeUnconfiguredAndSharedChoice(t *testing.T) {
	home := clearLocalEmbeddingsEnv(t)
	t.Setenv("KATA_HOME", t.TempDir())
	var output bytes.Buffer
	cmd := newFederationCmd()
	cmd.SilenceUsage = true
	cmd.SetOut(&output)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"embedding-recipe"})
	err := cmd.Execute()
	require.ErrorContains(t, err, "embeddings are not configured")
	require.Empty(t, output.String())
	require.NoError(t, embedlocal.RecordChoice())
	require.NoError(t, cmd.Execute())
	require.NotEmpty(t, output.String())
	output.Reset()
	require.NoError(t, os.WriteFile(filepath.Join(home, ".kenn", "embeddings", "search-by-meaning-server.json"), []byte(`{"future_access_rule":true}`), 0600))
	require.NoError(t, cmd.Execute())
	require.Contains(t, output.String(), embedlocal.Granite30MModel)
	output.Reset()
	require.NoError(t, os.Remove(filepath.Join(home, ".kenn", "embeddings", "search-by-meaning-server.json")))
	require.NoError(t, embedlocal.RecordServer(t.Context(), embedlocal.Server{URL: "http://127.0.0.1:12345/v1", Model: "shared-model", Dimensions: 4, Apps: []string{"kata"}}))
	require.NoError(t, cmd.Execute())
	var recipe embedding.ArtifactIdentity
	require.NoError(t, json.Unmarshal(output.Bytes(), &recipe))
	require.Equal(t, "shared-model", recipe.Model)
	output.Reset()
	t.Setenv("KATA_DSN", "postgres://example.invalid/kata")
	require.ErrorContains(t, cmd.Execute(), "embeddings are not configured")
	require.Empty(t, output.String())
}

func TestFederationEmbeddingRecipeOff(t *testing.T) {
	clearLocalEmbeddingsEnv(t)
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DSN", "")
	require.NoError(t, embedlocal.RecordChoice())
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[search.embeddings]\noff = true\nbase_url = \"http://localhost:11434/v1\"\nmodel = \"example\"\n"), 0o600))
	var output bytes.Buffer
	cmd := newFederationCmd()
	cmd.SilenceUsage = true
	cmd.SetOut(&output)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"embedding-recipe"})
	require.ErrorContains(t, cmd.Execute(), "embeddings are not configured")
	require.Empty(t, output.String())
}
