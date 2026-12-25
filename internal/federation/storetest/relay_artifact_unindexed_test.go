package storetest

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/search"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/vector"
)

func TestArtifactReusedWidePostgres(t *testing.T) {
	checkPostgresRelayArtifact(t, 4096, "reused")
}

func TestArtifactStoredUnindexedPostgres(t *testing.T) {
	checkPostgresRelayArtifact(t, 16_001, "stored_unindexed")
}

// A PostgreSQL relay forwards portable artifacts both ways, even when they
// exceed the local halfvec limit. Neither case needs a document provider.
func checkPostgresRelayArtifact(t *testing.T, dims int, wantState string) {
	t.Helper()
	ctx := t.Context()
	root := federationtest.NewRelayMatrixNode(t, "sqlite", "root-member", true)
	relay := federationtest.NewRelayMatrixNode(t, "postgres", "relay-member", true)
	leaf := federationtest.NewRelayMatrixNode(t, "sqlite", "leaf-member", true)
	project, err := root.Store.CreateProject(ctx, "unindexed-artifact-project")
	require.NoError(t, err)
	root.Project = project
	_, err = root.Store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
	require.NoError(t, root.Store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	federationtest.EnrollRelayMatrixReplica(t, root, relay, "unindexed-relay", true)
	federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "unindexed-leaf", false)
	issue, _, err := root.Store.CreateIssue(feddb.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: project.ID, Title: "Portable large vector", Author: "assistant"})
	require.NoError(t, err)
	federationtest.SyncRelayMatrixNode(t, relay)
	federationtest.SyncRelayMatrixNode(t, leaf)
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(provider.Close)
	client, err := embedding.New(embedding.Config{BaseURL: provider.URL, Model: "example-model", Dims: dims})
	require.NoError(t, err)
	var artifacts []embedding.EmbeddingArtifact
	for _, origin := range []*federationtest.RelayMatrixNode{root, leaf} {
		identity, err := client.ArtifactIdentity(project.UID, issue.UID, origin.Store.InstanceUID())
		require.NoError(t, err)
		values := make([]float32, dims)
		values[dims-1] = 1
		artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{values})
		require.NoError(t, err)
		durable, err := origin.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artifact)
		require.NoError(t, err)
		require.True(t, durable)
		artifacts = append(artifacts, artifact)
	}
	for range 3 {
		federationtest.SyncRelayMatrixNode(t, relay)
		federationtest.SyncRelayMatrixNode(t, leaf)
	}
	for _, node := range []*federationtest.RelayMatrixNode{root, relay, leaf} {
		for _, artifact := range artifacts {
			got, err := node.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, project.UID, artifact.Digest)
			require.NoError(t, err)
			require.Equal(t, artifact, got)
		}
	}
	ix, err := vector.OpenPostgres(ctx, relay.Store.(*pgstore.Store).DB)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ix.Close()) })
	worker := search.NewReconciler(relay.Store, ix, client, search.ReconcilerConfig{SweepEvery: time.Hour})
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- worker.Run(runCtx) }()
	t.Cleanup(func() {
		stop()
		require.ErrorIs(t, <-done, context.Canceled)
	})
	//nolint:kennlint // sleeptest: Native database and HTTP worker progress requires real I/O; bounded polling observes retained state.
	require.Eventually(t, func() bool {
		health := worker.Health()
		return health.LastSuccessAt != nil || health.LastError != ""
	}, 10*time.Second, 10*time.Millisecond)
	health := worker.Health()
	if wantState == "reused" {
		require.Empty(t, health.LastError)
		require.EqualValues(t, 1, health.Embedded)
	} else {
		require.Contains(t, health.LastError, "16000")
	}
	require.Zero(t, calls.Load(), "retained artifacts never need a document provider")
	server := daemon.NewServer(httpd.Config{DB: relay.Store, VectorIndex: ix, Embedder: client, Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true}})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	for _, path := range []string{fmt.Sprintf("/api/v1/projects/%d/federation/status", relay.Project.ID), fmt.Sprintf("/api/v1/projects/%d/search?q=Portable&mode=lexical", relay.Project.ID)} {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+path, nil)
		require.NoError(t, err)
		request.Header.Set("Authorization", "Bearer "+relay.UserToken)
		response, err := httpServer.Client().Do(request)
		require.NoError(t, err)
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusOK, response.StatusCode, string(body))
		if path == fmt.Sprintf("/api/v1/projects/%d/federation/status", relay.Project.ID) {
			require.Contains(t, string(body), `"state":"`+wantState+`"`)
			require.NotContains(t, string(body), "vector_bytes")
		} else {
			require.Contains(t, string(body), issue.UID)
		}
	}
	require.Zero(t, calls.Load(), "status and lexical fallback never embed")
}
