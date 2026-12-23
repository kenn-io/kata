package daemontest

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/vector"
	kitvec "go.kenn.io/kit/vector"
)

// NewFederationSearchHub starts a hub with one indexed issue. It returns the
// hub, its index, the project, the issue, and the index generation.
func NewFederationSearchHub(t *testing.T) (*testenv.Env, *vector.Index, db.Project, db.Issue, string) {
	t.Helper()
	ctx := t.Context()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Input []string `json:"input"`
		}
		assert.NoError(t, json.UnmarshalRead(r.Body, &input))
		data := make([]map[string]any, len(input.Input))
		for i := range data {
			data[i] = map[string]any{"embedding": []float32{1, 0}}
		}
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"data": data}))
	}))
	t.Cleanup(provider.Close)
	emb, err := embedding.New(embedding.Config{BaseURL: provider.URL, Model: "example", Dims: 2})
	require.NoError(t, err)
	idx, err := vector.Open(ctx, filepath.Join(t.TempDir(), "vectors.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, idx.Close()) })
	manager, err := daemon.NewWebSessionManager(daemon.WebSessionManagerConfig{Origin: "https://tasks.example", InstanceID: "hub"})
	require.NoError(t, err)
	hub := testenv.New(t, func(cfg *daemon.ServerConfig) { cfg.Embedder, cfg.VectorIndex, cfg.WebSessions = emb, idx, manager })
	project, issue := CreateClaimHubIssue(t, hub)
	_, err = idx.RefreshMirror(ctx, hub.DB, nil)
	require.NoError(t, err)
	key := emb.Generation().Fingerprint()
	require.NoError(t, idx.EnsureBuilding(ctx, key, emb.Generation()))
	_, err = idx.Fill(ctx, key, LeaseRecoveryEmbedder{}.EncodeFunc(), 64, nil, nil)
	require.NoError(t, err)
	require.NoError(t, idx.CutOver(ctx, key))
	return hub, idx, project, issue, key
}

// LeaseRecoveryEmbedder embeds every text as the same vector.
type LeaseRecoveryEmbedder struct{}

// Generation identifies the fixed test model.
func (LeaseRecoveryEmbedder) Generation() kitvec.Generation {
	return kitvec.Generation{Model: "lease-recovery", Dimensions: 2}
}

// BatchSize returns the number of texts per batch.
func (LeaseRecoveryEmbedder) BatchSize() int { return 64 }

// EncodeFunc returns the fixed vector for each text.
func (LeaseRecoveryEmbedder) EncodeFunc() kitvec.EncodeFunc {
	return func(_ context.Context, texts []string) ([][]float32, error) {
		vectors := make([][]float32, len(texts))
		for i := range texts {
			vectors[i] = []float32{1, 0}
		}
		return vectors, nil
	}
}
