package storetest

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json/v2"
	"iter"
	"path/filepath"
	"strings"
	"testing"

	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/federation/federationtest"
)

func TestRelayPreparedArtifactBackupRoundTrip(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := federationtest.NewRelayMatrixNode(t, backend, "company-member")
			personal := federationtest.NewRelayMatrixNode(t, backend, "personal-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			project, err := root.Store.CreateProject(t.Context(), "shared-project")
			require.NoError(t, err)
			root.Project = project
			_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
			require.NoError(t, root.Store.PinRootAuthority(t.Context(), db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
			issue, _, err := root.Store.CreateIssue(feddb.WithRootAttribution(t.Context(), root.Signer, root.Account), db.CreateIssueParams{ProjectID: project.ID, Author: "source-agent", Title: "Retained artifact source"})
			require.NoError(t, err)
			identity := embedding.ArtifactIdentity{ProjectUID: project.UID, IssueUID: issue.UID, ProducerInstanceUID: root.Store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}
			artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{1, 0}})
			require.NoError(t, err)
			_, err = root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(t.Context(), artifact)
			require.NoError(t, err)
			federationtest.EnrollRelayMatrixReplica(t, root, personal, "personal-alias", true)
			federationtest.SyncRelayMatrixNode(t, personal)
			binding, err := personal.Store.FederationBindingByProject(t.Context(), personal.Project.ID)
			require.NoError(t, err)
			creator := root.Store.(interface {
				CreateRelayReset(context.Context, string, db.RootAttributionSigner) (db.RelayResetCheckpoint, error)
			})
			_, err = creator.CreateRelayReset(t.Context(), binding.RelayConfig.BindingUID, root.Signer)
			require.NoError(t, err)
			executor := root.Store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			query := "DELETE FROM events WHERE project_id=?"
			if backend == "postgres" {
				query = "DELETE FROM events WHERE project_id=$1"
			}
			_, err = executor.ExecContext(t.Context(), query, project.ID)
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, personal)

			postCheckpoint, _, err := root.Store.CreateIssue(feddb.WithRootAttribution(t.Context(), root.Signer, root.Account), db.CreateIssueParams{ProjectID: project.ID, Author: "source-agent", Title: "Post-checkpoint artifact source"})
			require.NoError(t, err)
			postCheckpointArtifact := relayBackupArtifact(t, root, postCheckpoint)
			_, err = root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(t.Context(), postCheckpointArtifact)
			require.NoError(t, err)
			_, _, changed, err := root.Store.SoftDeleteIssue(t.Context(), issue.ID, root.Account, "")
			require.NoError(t, err)
			require.True(t, changed)
			_, restoredEvent, changed, err := root.Store.RestoreIssue(t.Context(), issue.ID, root.Account)
			require.NoError(t, err)
			require.True(t, changed)
			require.NotNil(t, restoredEvent)
			federationtest.SyncRelayMatrixNode(t, personal)

			federationtest.EnrollRelayMatrixReplica(t, personal, leaf, "leaf-alias", false)
			federationtest.SyncRelayMatrixNode(t, leaf)
			leafBinding, err := leaf.Store.FederationBindingByProject(t.Context(), leaf.Project.ID)
			require.NoError(t, err)
			forwarder := personal.Store.(interface {
				CreateRelayReset(context.Context, string, db.RootAttributionSigner) (db.RelayResetCheckpoint, error)
			})
			forwarded, err := forwarder.CreateRelayReset(t.Context(), leafBinding.RelayConfig.BindingUID, db.RootAttributionSigner{})
			require.NoError(t, err)
			preparedEpoch := forwarded.Translation.Authority.Epoch
			var checkpointArtifacts []embedding.ArtifactManifest
			require.NoError(t, json.Unmarshal(forwarded.Snapshot.Artifacts, &checkpointArtifacts))
			var checkpointArtifactDigests []string
			for _, manifest := range checkpointArtifacts {
				checkpointArtifactDigests = append(checkpointArtifactDigests, manifest.Digest)
			}
			require.Contains(t, checkpointArtifactDigests, artifact.Digest)
			require.NotContains(t, checkpointArtifactDigests, postCheckpointArtifact.Digest, "the live artifact was retained after the older checkpoint was signed")
			personalEnrollments, err := personal.Store.ListProjectFederationEnrollments(t.Context(), personal.Project.ID)
			require.NoError(t, err)
			var preparedGrant *db.FederationEnrollment
			for i := range personalEnrollments {
				if personalEnrollments[i].RelayBindingUID == leafBinding.RelayConfig.BindingUID {
					preparedGrant = &personalEnrollments[i]
					break
				}
			}
			require.NotNil(t, preparedGrant)
			require.Equal(t, preparedGrant.RelayResetEpoch+1, preparedEpoch)

			records := collectPreparedRelayBackupRecords(t, personal.Store)
			preparedOutbox := map[string][]db.RelayOutboxExport{}
			for _, record := range records {
				outbox, ok := record.(*db.RelayOutboxExport)
				if ok && outbox.BindingUID == leafBinding.RelayConfig.BindingUID && outbox.ResetEpoch == preparedEpoch && !outbox.Acknowledged {
					preparedOutbox[outbox.Stream] = append(preparedOutbox[outbox.Stream], *outbox)
				}
			}
			require.NotEmpty(t, preparedOutbox[db.RelayStreamEvent], "the backup carries prepared post-checkpoint events at N+1")
			require.NotEmpty(t, preparedOutbox[db.RelayStreamReceipt], "the backup carries prepared post-checkpoint receipts at N+1")
			require.NotEmpty(t, preparedOutbox[db.RelayStreamArtifact], "the backup carries prepared current artifact manifests at N+1")
			require.Contains(t, relayBackupOutboxSourceUIDs(preparedOutbox[db.RelayStreamArtifact]), artifact.Digest+":"+restoredEvent.UID, "the backup retains the restored offer generation")
			var preparedArtifacts []db.RelayOutboxExport
			for _, outbox := range preparedOutbox[db.RelayStreamArtifact] {
				if outbox.SourceUID == artifact.Digest+":"+restoredEvent.UID || db.ValidRelayArtifactSourceUID(outbox.SourceUID, postCheckpointArtifact.Digest) {
					preparedArtifacts = append(preparedArtifacts, outbox)
				}
			}
			require.Len(t, preparedArtifacts, 2, "the backup retains the restored offer generation and a live offer absent from the older checkpoint")

			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(t.Context(), records, db.ImportOptions{}), "a full backup must restore while reset activation is still deferred")
			restoredEnrollments, err := restored.ListProjectFederationEnrollments(t.Context(), personal.Project.ID)
			require.NoError(t, err)
			var restoredGrant *db.FederationEnrollment
			for i := range restoredEnrollments {
				if restoredEnrollments[i].RelayBindingUID == leafBinding.RelayConfig.BindingUID {
					restoredGrant = &restoredEnrollments[i]
					break
				}
			}
			require.NotNil(t, restoredGrant)
			require.Equal(t, preparedGrant.RelayResetEpoch, restoredGrant.RelayResetEpoch,
				"restore must retain the child at epoch N until an authenticated N+1 request activates the checkpoint")
			restoredOutbox := collectRelayOutbox(t, restored)
			for _, stream := range []string{db.RelayStreamEvent, db.RelayStreamReceipt} {
				for _, preparedDelivery := range preparedOutbox[stream] {
					require.Contains(t, restoredOutbox, preparedDelivery)
				}
			}
			for _, preparedArtifact := range preparedArtifacts {
				require.Contains(t, restoredOutbox, preparedArtifact)
			}
		})
	}
}

func relayBackupArtifact(t *testing.T, node *federationtest.RelayMatrixNode, issue db.Issue) embedding.EmbeddingArtifact {
	t.Helper()
	identity := embedding.ArtifactIdentity{ProjectUID: node.Project.UID, IssueUID: issue.UID, ProducerInstanceUID: node.Store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("b", 64)}
	artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{0, 1}})
	require.NoError(t, err)
	return artifact
}

func relayBackupOutboxSourceUIDs(records []db.RelayOutboxExport) []string {
	var sourceUIDs []string
	for _, record := range records {
		sourceUIDs = append(sourceUIDs, record.SourceUID)
	}
	return sourceUIDs
}

func collectPreparedRelayBackupRecords(t *testing.T, store db.Storage) []db.ImportRecord {
	t.Helper()
	records, err := dbtest.CollectImportRecords(t.Context(), store, db.ExportFilter{IncludeDeleted: true})
	require.NoError(t, err)
	appendRecords := func(stream iter.Seq2[db.ImportRecord, error]) {
		t.Helper()
		for record, err := range stream {
			require.NoError(t, err)
			records = append(records, record)
		}
	}
	appendRecords(store.ExportProjectAccess(t.Context()))
	appendRecords(store.ExportAttribution(t.Context(), db.ExportFilter{IncludeDeleted: true}))
	appendRecords(store.ExportRelayState(t.Context()))
	artifacts := store.(db.EmbeddingArtifactExporter)
	appendRecords(artifacts.ExportEmbeddingArtifacts(t.Context(), db.ExportFilter{IncludeDeleted: true}))
	return records
}

func collectRelayOutbox(t *testing.T, store db.Storage) []db.RelayOutboxExport {
	t.Helper()
	var outbox []db.RelayOutboxExport
	for record, err := range store.ExportRelayState(t.Context()) {
		require.NoError(t, err)
		if item, ok := record.(*db.RelayOutboxExport); ok {
			outbox = append(outbox, *item)
		}
	}
	return outbox
}

func newRelayBackupRestoreStore(t *testing.T, backend string) db.Storage {
	t.Helper()
	var store db.Storage
	if backend == "sqlite" {
		opened, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "restore.db"))
		require.NoError(t, err)
		store = opened
	} else {
		dsn, cleanup := pgstoretest.NewDatabase(t, t.Context())
		t.Cleanup(cleanup)
		opened, err := pgstore.Open(t.Context(), dsn)
		require.NoError(t, err)
		store = opened
	}
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}
