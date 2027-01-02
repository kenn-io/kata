package daemoncmd

import (
	"context"
	"crypto/ed25519"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedlocal"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
)

// R7/runtime: daemon startup publishes its root producer assignment through the
// same broadcaster as ordinary committed project metadata changes.
func TestStartEmbeddingReconcilerPublishesProducerSelection(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	store := realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db"))
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(ctx, "root-producer-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Root worker content", Author: "member"})
	require.NoError(t, err)
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]}]}`))
	}))
	t.Cleanup(provider.Close)
	ec := config.EmbeddingsConfig{BaseURL: provider.URL, Model: "example-model", Dims: 2, APIKey: "producer-test-secret"}
	client, _, err := PreflightEmbeddingStartup(ec, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	broadcaster := httpd.NewEventBroadcaster()
	sub := broadcaster.Subscribe(httpd.SubFilter{ProjectID: project.ID})
	t.Cleanup(sub.Unsub)
	workers := NewDaemonWorkerGroup()
	_, idx, health, _, err := startEmbeddingReconciler(ctx, workers, nil, ec, client, filepath.Join(home, "vectors.db"), store, broadcaster, log.New(io.Discard, "", 0))
	require.NoError(t, err)
	// t.Context() is already canceled when cleanup runs.
	t.Cleanup(func() {
		cancel()
		require.True(t, workers.Wait(context.WithoutCancel(t.Context())))
		require.NoError(t, idx.Close())
	})
	//nolint:kennlint // sleeptest: Native database and HTTP worker progress requires real I/O; bounded polling observes retained state.
	require.Eventually(t, func() bool { return health().LastSuccessAt != nil }, 10*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 1, calls.Load())
	current, err := store.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	producer, err := db.ProjectEmbeddingProducerFromMetadata(current.Metadata)
	require.NoError(t, err)
	require.NotNil(t, producer)
	require.Equal(t, store.InstanceUID(), producer.ProducerInstanceUID)
	select {
	case msg := <-sub.Ch:
		require.NotNil(t, msg.Event)
		require.Equal(t, "project.metadata_updated", msg.Event.Type)
		require.Equal(t, "system", msg.Event.Actor)
		retained, err := store.EventsByUIDs(ctx, project.ID, []string{msg.Event.UID})
		require.NoError(t, err)
		require.Len(t, retained, 1)
	case <-time.After(time.Second):
		t.Fatal("root producer assignment missing from live publisher")
	}
}

func TestLocalEmbeddingsTurnOffWithoutProjectAccess(t *testing.T) {
	clitest.ClearLocalEmbeddingsEnv(t)
	home := clitest.SetupKataEnv(t)
	path := filepath.Join(home, "kata.db")
	store := realdaemon.OpenKataTestDB(t, path)
	require.NoError(t, store.Close())
	old := config.BuiltInAvailable
	t.Cleanup(func() { config.BuiltInAvailable = old })
	config.BuiltInAvailable = func() bool { return true }
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[search.embeddings]\nlocal=true\nmodel='nomic-embed-text'\n"), 0o600))
	cfg, err := config.ReadSearchConfig()
	require.NoError(t, err)
	require.True(t, cfg.Embeddings.BuiltInDefault)
	setup := &localEmbeddingsSetup{embeddings: cfg.Embeddings}
	setup.activate = func(ec config.EmbeddingsConfig, _ *embedding.Client, _ string) (config.EmbeddingsConfig, *embedding.Client, error) {
		selected, client, _, _, err := sharedNomicFallback(t.Context(), store, ec, path)
		return selected, client, err
	}
	require.NoError(t, setup.TurnOff(t.Context()))
	require.True(t, setup.embeddings.Off)
}

func TestSharedNomicFallback(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	ctx := t.Context()
	store := realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db"))
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	old := config.BuiltInAvailable
	t.Cleanup(func() { config.BuiltInAvailable = old })
	config.BuiltInAvailable = func() bool { return true }
	stockOllama := []byte("[search.embeddings]\nbase_url='http://localhost:11434/v1'\nmodel='nomic-embed-text'\ndims=768\n")
	cfg, err := config.ParseSearchConfig(stockOllama)
	require.NoError(t, err)
	current := cfg.Embeddings
	nomic := current
	nomic.Model, nomic.Dims = embedlocal.TextModel, 768
	client, _, err := PreflightEmbeddingStartup(nomic, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	recipe, err := client.ArtifactIdentity("", "", "")
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "receiver")
	require.NoError(t, err)
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	other := "01HZNQ7VFPK1XGD8R5MABCD4EA"
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: other, KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	setProducer := func(producerID string, identity embedding.ArtifactIdentity) {
		project, err = store.ProjectByID(ctx, project.ID)
		require.NoError(t, err)
		raw, err := json.Marshal(db.ProjectEmbeddingProducer{ProducerInstanceUID: producerID, Recipe: identity})
		require.NoError(t, err)
		_, err = store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{ProjectID: project.ID, Actor: "test", IfMatchRev: &project.Revision, Patch: map[string]jsontext.Value{db.ProjectEmbeddingMetadataKey: raw}})
		require.NoError(t, err)
	}
	_, _, _, use, err := sharedNomicFallback(ctx, store, current, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	require.False(t, use)
	tagged, err := config.ParseSearchConfig([]byte("[search.embeddings]\nbase_url='http://localhost:11434/v1'\nmodel='nomic-embed-text:latest'\ndims=768\n"))
	require.NoError(t, err)
	nomic.Model = "nomic-embed-text:latest"
	taggedClient, _, err := PreflightEmbeddingStartup(nomic, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	taggedRecipe, err := taggedClient.ArtifactIdentity("", "", "")
	require.NoError(t, err)
	setProducer(other, taggedRecipe)
	taggedFallback, _, _, use, err := sharedNomicFallback(ctx, store, current, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	require.True(t, use)
	require.Equal(t, nomic.Model, taggedFallback.Model)
	setProducer(other, recipe)
	fallback, _, _, use, err := sharedNomicFallback(ctx, store, tagged.Embeddings, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	require.True(t, use)
	require.Equal(t, embedlocal.TextModel, fallback.Model)
	require.Equal(t, embeddingProviderIdentity(current), embeddingProviderIdentity(fallback))
	t.Run("receiver installs Nomic on startup", func(t *testing.T) {
		clitest.ClearLocalEmbeddingsEnv(t)
		clitest.ResetFlags(t)
		t.Setenv("KATA_DSN", "")
		require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), stockOllama, 0o600))
		oldInstall := localEmbeddingsInstall
		var calls atomic.Int32
		t.Cleanup(func() {
			localEmbeddingsInstall = oldInstall
			require.EqualValues(t, 1, calls.Load())
		})
		installed := make(chan embedlocal.InstallOptions, 1)
		localEmbeddingsInstall = func(_ context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
			if calls.Add(1) == 1 {
				installed <- opts
			}
			return embedlocal.Installation{}, nil
		}
		launchDaemonWithTimeout(t, 10*time.Second)
		select {
		case opts := <-installed:
			require.Equal(t, embedlocal.TextModel, opts.Model)
			approved, err := opts.Confirm(ctx, 1)
			require.NoError(t, err)
			require.True(t, approved)
		case <-time.After(5 * time.Second):
			t.Fatal("receiver did not install Nomic before its first query")
		}
	})
	setProducer(store.InstanceUID(), recipe)
	_, _, _, use, err = sharedNomicFallback(ctx, store, current, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	require.True(t, use, "a non-root relay follows its root's producer pin")
	granite, _, err := PreflightEmbeddingStartup(current, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	graniteRecipe, err := granite.ArtifactIdentity("", "", "")
	require.NoError(t, err)
	setProducer(other, graniteRecipe)
	_, _, _, use, err = sharedNomicFallback(ctx, store, current, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	require.False(t, use)
	setProducer(other, recipe)
	replica, err := store.CreateProject(ctx, "direct-replica")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: replica.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: 42, HubProjectUID: replica.UID, Actor: "member", Enabled: true})
	require.NoError(t, err)
	_, _, _, use, err = sharedNomicFallback(ctx, store, current, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	require.True(t, use, "an unpinned direct replica does not prevent Nomic fallback")
	root, err := store.CreateProject(ctx, "root")
	require.NoError(t, err)
	_, _, _, use, err = sharedNomicFallback(ctx, store, current, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	require.False(t, use, "an unpinned project without a producer is a legacy root")
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: root.ID, Role: db.FederationRoleHub, HubProjectID: root.ID, HubProjectUID: root.UID, Enabled: true})
	require.NoError(t, err)
	_, _, _, use, err = sharedNomicFallback(ctx, store, current, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	require.False(t, use, "an unpinned hosted hub without a producer is a local root")
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: root.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	_, _, _, use, err = sharedNomicFallback(ctx, store, current, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	require.False(t, use)
	project = root
	setProducer(other, recipe)
	_, _, _, use, err = sharedNomicFallback(ctx, store, current, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	require.True(t, use, "a root follows its remote producer's stock Nomic recipe")
	setProducer(store.InstanceUID(), recipe)
	_, _, _, use, err = sharedNomicFallback(ctx, store, current, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	require.False(t, use, "a root producing its own vectors moves to Granite")
}
