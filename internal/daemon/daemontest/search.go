package daemontest

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitvec "go.kenn.io/kit/vector"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/vector"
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
	manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{Origin: "https://tasks.example", InstanceID: "hub"})
	require.NoError(t, err)
	hub := testenv.New(t, func(cfg *httpd.Config) { cfg.Embedder, cfg.VectorIndex, cfg.WebSessions = emb, idx, manager })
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

// NewDirectSpokeSearchFixture starts a spoke whose hub has one issue that the
// spoke has not pulled.
func NewDirectSpokeSearchFixture(t *testing.T) (*testenv.Env, db.Project, db.Issue, db.Issue) {
	t.Helper()
	_, spoke, replica, issue, unpulled := NewDirectSpokeSearchFixtureWithHub(t)
	return spoke, replica, issue, unpulled
}

// NewDirectSpokeSearchFixtureWithHub is NewDirectSpokeSearchFixture, and also
// returns the hub.
func NewDirectSpokeSearchFixtureWithHub(t *testing.T) (*testenv.Env, *testenv.Env, db.Project, db.Issue, db.Issue) {
	t.Helper()
	ctx := t.Context()
	hub, idx, project, issue, key := NewFederationSearchHub(t)
	unpulled, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "unpulled issue", Author: "tester"})
	require.NoError(t, err)
	_, err = idx.RefreshMirror(ctx, hub.DB, nil)
	require.NoError(t, err)
	_, err = idx.Fill(ctx, key, LeaseRecoveryEmbedder{}.EncodeFunc(), 64, nil, nil)
	require.NoError(t, err)
	manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{Origin: "https://spoke.example", InstanceID: "spoke"})
	require.NoError(t, err)
	spoke := testenv.New(t, func(cfg *httpd.Config) {
		cfg.EmbeddingUnavailableReason = "local vector index unavailable"
		cfg.WebSessions = manager
	})
	replica, err := spoke.DB.CreateProjectWithUID(ctx, project.Name, project.UID)
	require.NoError(t, err)
	_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: replica.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: project.ID, HubProjectUID: project.UID, Actor: "tester", Enabled: true, PushEnabled: true})
	require.NoError(t, err)
	events, err := hub.DB.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, IssueUID: issue.UID, Types: []string{"issue.created"}, Limit: 1})
	require.NoError(t, err)
	require.Len(t, events, 1)
	e := events[0]
	_, err = spoke.DB.InsertRemoteEvent(ctx, replica.ID, db.RemoteEvent{EventUID: e.UID, OriginInstanceUID: e.OriginInstanceUID, ProjectUID: e.ProjectUID, ProjectName: e.ProjectName, IssueUID: e.IssueUID, RelatedIssueUID: e.RelatedIssueUID, Type: e.Type, Actor: e.Actor, HLCPhysicalMS: e.HLCPhysicalMS, HLCCounter: e.HLCCounter, ContentHash: e.ContentHash, Payload: jsontext.Value(e.Payload), CreatedAt: e.CreatedAt})
	require.NoError(t, err)
	require.NoError(t, spoke.DB.MaterializeFederatedProject(ctx, replica.ID))
	grant := CreateClaimEnrollment(t, hub, project.ID, spoke.DB.InstanceUID(), "pull")
	require.NoError(t, config.WriteFederationCredential(replica.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: project.ID, Token: grant.Token}))
	return hub, spoke, replica, issue, unpulled
}
