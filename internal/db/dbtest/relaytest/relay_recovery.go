package relaytest

import (
	"crypto/ed25519"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/uid"
)

// RunRelayRecoveryStorage exercises the shared storage contracts for relay
// cursor inspection, outbox digest lookup, artifact rewind, root rollback
// detection, checkpoint metadata, omission witnesses, and pending replacement
// root epochs across SQLite and PostgreSQL.
func RunRelayRecoveryStorage(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "relay-recovery-storage")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:     project.ID,
		Role:          db.FederationRoleSpoke,
		HubURL:        "https://hub.example",
		HubProjectID:  42,
		HubProjectUID: project.UID,
		Actor:         "member",
		Enabled:       true,
		PushEnabled:   true,
	})
	require.NoError(t, err)

	rootUID := "00000000000000000000000002"
	rootPub, rootPriv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	pin := db.RootKeyPin{
		ProjectUID:   project.UID,
		AuthorityUID: rootUID,
		KeyID:        db.RootPublicKeyID(rootPub),
		PublicKey:    rootPub,
	}
	require.NoError(t, store.PinRootAuthority(ctx, pin))

	bindingUID, err := uid.New()
	require.NoError(t, err)
	_, err = store.SetRelayBindingConfig(ctx, project.ID, db.RelayBindingConfig{
		ProtocolVersion:     db.RelayProtocolVersion,
		BindingUID:          bindingUID,
		UpstreamInstanceUID: rootUID,
		AuthorityUID:        rootUID,
		HubPath:             []string{rootUID, store.InstanceUID()},
		LocalActor:          "member",
		ResetEpoch:          1,
	})
	require.NoError(t, err)

	// 1. Outbox/inbox cursor state + exact outbox digest lookup.
	localIssue1, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "Local issue 1",
		Author:    "member",
	})
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "Local issue 2",
		Author:    "member",
	})
	require.NoError(t, err)

	offered, err := store.PendingRelayDeliveries(ctx, bindingUID, db.RelayStreamEvent, 10)
	require.NoError(t, err)
	require.Len(t, offered, 2)
	require.NoError(t, store.AckRelayDeliveries(ctx, bindingUID, 1, db.RelayStreamEvent, offered[0].Sequence, offered[0].Digest))

	digest0, found, err := store.RelayOutboxDigestAt(ctx, bindingUID, db.RelayStreamEvent, 1, offered[0].Sequence)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, offered[0].Digest, digest0)

	_, found, err = store.RelayOutboxDigestAt(ctx, bindingUID, db.RelayStreamEvent, 1, 0)
	require.NoError(t, err)
	require.False(t, found)
	_, found, err = store.RelayOutboxDigestAt(ctx, bindingUID, db.RelayStreamEvent, 1, offered[1].Sequence+99)
	require.NoError(t, err)
	require.False(t, found)

	// Accept one root-authored inbound event and its root receipt.
	rootIssueUID, err := uid.New()
	require.NoError(t, err)
	rootEvent := dbtest.NewRemoteEvent(
		t, project, &rootIssueUID, "issue.created", "root-member", rootUID, 101,
		dbtest.IssueDocument(t, rootIssueUID, jsontext.Value(`{"uid":"`+rootIssueUID+`","title":"Root task","author":"root-member","metadata":{}}`)),
	)
	rootEventBody, err := db.EncodeRelaySourceEvent(rootEvent)
	require.NoError(t, err)
	inboundEventEnv, err := db.SealRelayEnvelope(db.RelayEnvelope{
		Version:             db.RelayProtocolVersion,
		BindingUID:          bindingUID,
		ProjectUID:          project.UID,
		AuthorityUID:        rootUID,
		SenderInstanceUID:   rootUID,
		ReceiverInstanceUID: store.InstanceUID(),
		Epoch:               1,
		Sequence:            1,
		Stream:              db.RelayStreamEvent,
		Path:                []string{rootUID},
		SourceUID:           rootEvent.EventUID,
		SourceHash:          rootEvent.ContentHash,
		Body:                rootEventBody,
	})
	require.NoError(t, err)
	_, err = store.AcceptRelayDeliveries(ctx, bindingUID, db.RelayBatch{
		Stream:    db.RelayStreamEvent,
		Envelopes: []db.RelayEnvelope{inboundEventEnv},
	})
	require.NoError(t, err)

	rootReceipt, err := db.SignRootReceipt(db.AttributionReceipt{
		Version:            1,
		ProjectUID:         project.UID,
		EventUID:           rootEvent.EventUID,
		ContentHash:        rootEvent.ContentHash,
		AuthorityUID:       rootUID,
		AccountableActor:   "root-member",
		SourceActor:        rootEvent.Actor,
		IngressInstanceUID: rootUID,
		AcceptedAt:         time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
		ResetEpoch:         1,
		Sequence:           1,
		KeyID:              pin.KeyID,
	}, rootPriv)
	require.NoError(t, err)
	rootReceiptBody, err := json.Marshal(rootReceipt)
	require.NoError(t, err)
	inboundReceiptEnv, err := db.SealRelayEnvelope(db.RelayEnvelope{
		Version:             db.RelayProtocolVersion,
		BindingUID:          bindingUID,
		ProjectUID:          project.UID,
		AuthorityUID:        rootUID,
		SenderInstanceUID:   rootUID,
		ReceiverInstanceUID: store.InstanceUID(),
		Epoch:               1,
		Sequence:            1,
		Stream:              db.RelayStreamReceipt,
		Path:                []string{rootUID},
		SourceUID:           rootEvent.EventUID,
		SourceHash:          rootEvent.ContentHash,
		Body:                rootReceiptBody,
	})
	require.NoError(t, err)
	_, err = store.AcceptRelayDeliveries(ctx, bindingUID, db.RelayBatch{
		Stream:    db.RelayStreamReceipt,
		Envelopes: []db.RelayEnvelope{inboundReceiptEnv},
	})
	require.NoError(t, err)

	// Retain a local embedding artifact and verify RewindRelayArtifactDeliveries
	// reopens acknowledged upstream offers without rolling back emitted_through.
	artifacts := store.(db.EmbeddingArtifactStorage)
	artID := embedding.ArtifactIdentity{
		ProjectUID:          project.UID,
		IssueUID:            localIssue1.UID,
		ProducerInstanceUID: store.InstanceUID(),
		Provider:            "openai-compatible",
		Model:               "example-model",
		Dimensions:          2,
		InputType:           "none",
		Normalization:       "none",
		Preprocessing:       "kata.issue/v2",
		RecipeVersion:       2,
		SplitMaxRunes:       2000,
		SplitOverlap:        200,
		RecipeFingerprint:   strings.Repeat("b", 64),
	}
	art, err := embedding.NewArtifact(artID, embedding.EmbedText(localIssue1.Title, localIssue1.Body), [][]float32{{1, 0}})
	require.NoError(t, err)
	durable, err := artifacts.RetainEmbeddingArtifact(ctx, art)
	require.NoError(t, err)
	require.True(t, durable)

	artOffers, err := store.PendingRelayDeliveries(ctx, bindingUID, db.RelayStreamArtifact, 10)
	require.NoError(t, err)
	require.Len(t, artOffers, 1)
	require.NoError(t, store.AckRelayDeliveries(ctx, bindingUID, 1, db.RelayStreamArtifact, artOffers[0].Sequence, artOffers[0].Digest))

	cursor, err := store.RelayBindingCursorState(ctx, bindingUID, 1)
	require.NoError(t, err)
	require.Equal(t, offered[0].Sequence, cursor.EventAcknowledged)
	require.Equal(t, offered[1].Sequence, cursor.EventHead)
	require.Equal(t, offered[1].Digest, cursor.EventHeadDigest)
	require.Equal(t, int64(1), cursor.EventAccepted)
	require.Equal(t, inboundEventEnv.Digest, cursor.EventAcceptedDigest)
	require.Equal(t, int64(1), cursor.ReceiptAccepted)
	require.Equal(t, artOffers[0].Sequence, cursor.ArtifactEmitted)
	require.Equal(t, artOffers[0].Sequence, cursor.ArtifactAcknowledged)
	require.Equal(t, artOffers[0].Sequence, cursor.ArtifactHead)
	require.Equal(t, artOffers[0].Digest, cursor.ArtifactHeadDigest)

	rewound, err := store.RewindRelayArtifactDeliveries(ctx, bindingUID, 1, 0)
	require.NoError(t, err)
	require.Equal(t, 1, rewound)
	cursorAfterRewind, err := store.RelayBindingCursorState(ctx, bindingUID, 1)
	require.NoError(t, err)
	require.Equal(t, int64(0), cursorAfterRewind.ArtifactAcknowledged)
	require.Equal(t, artOffers[0].Sequence, cursorAfterRewind.ArtifactEmitted,
		"artifact rewind must preserve emitted_through")
	reopenedArts, err := store.PendingRelayDeliveries(ctx, bindingUID, db.RelayStreamArtifact, 10)
	require.NoError(t, err)
	require.Equal(t, artOffers, reopenedArts)
	require.NoError(t, store.AckRelayDeliveries(ctx, bindingUID, 1, db.RelayStreamArtifact, reopenedArts[0].Sequence, reopenedArts[0].Digest))

	// 2. Root rollback detection & checkpoint omission witness persistence.
	rbInfo, err := store.RelayRootRollbackState(ctx, db.RelayRootRollbackQuery{
		ProjectID:        project.ID,
		ProjectUID:       project.UID,
		BindingUID:       bindingUID,
		Epoch:            1,
		HubEventHead:     0,
		HubReceiptHead:   0,
	})
	require.NoError(t, err)
	require.True(t, rbInfo.HasAnyHubRollback)
	require.True(t, rbInfo.HasRootOnlyRollback)
	require.Positive(t, rbInfo.RootOnlyCount)

	rootOnlyOmitted, err := store.RecordRelayCheckpointOmissions(
		ctx, project.ID, project.UID, bindingUID, 1, map[string]struct{}{},
	)
	require.NoError(t, err)
	require.True(t, rootOnlyOmitted)

	noneOmitted, err := store.RecordRelayCheckpointOmissions(
		ctx, project.ID, project.UID, bindingUID, 1, map[string]struct{}{rootEvent.EventUID: {}},
	)
	require.NoError(t, err)
	require.False(t, noneOmitted)

	// 3. Pending replacement root epoch monotonicity.
	pendingEpoch, err := store.RelayPendingReplacementRootEpoch(ctx, project.UID)
	require.NoError(t, err)
	require.Equal(t, int64(0), pendingEpoch)

	require.NoError(t, store.RecordRelayPendingReplacementRootEpoch(ctx, project.UID, 3))
	pendingEpoch, err = store.RelayPendingReplacementRootEpoch(ctx, project.UID)
	require.NoError(t, err)
	require.Equal(t, int64(3), pendingEpoch)

	require.NoError(t, store.RecordRelayPendingReplacementRootEpoch(ctx, project.UID, 2))
	pendingEpoch, err = store.RelayPendingReplacementRootEpoch(ctx, project.UID)
	require.NoError(t, err)
	require.Equal(t, int64(3), pendingEpoch, "pending replacement root epoch must never move backwards")

	require.NoError(t, store.RecordRelayPendingReplacementRootEpoch(ctx, project.UID, 5))
	pendingEpoch, err = store.RelayPendingReplacementRootEpoch(ctx, project.UID)
	require.NoError(t, err)
	require.Equal(t, int64(5), pendingEpoch)

	// 4. Checkpoint metadata and fast root-rollback marker check.
	active, err := store.RelayRootRollbackActive(ctx, project.UID)
	require.NoError(t, err)
	require.False(t, active)

	// ACK the remaining local event and accept root receipts for both local
	// events on the relay receipt stream so InstallRelayReset is unblocked.
	require.NoError(t, store.AckRelayDeliveries(ctx, bindingUID, 1, db.RelayStreamEvent, offered[1].Sequence, offered[1].Digest))
	localReceiptEnvs := make([]db.RelayEnvelope, 0, len(offered))
	for i, env := range offered {
		localReceipt, rErr := db.SignRootReceipt(db.AttributionReceipt{
			Version:            1,
			ProjectUID:         project.UID,
			EventUID:           env.SourceUID,
			ContentHash:        env.SourceHash,
			AuthorityUID:       rootUID,
			AccountableActor:   "member",
			SourceActor:        "member",
			IngressInstanceUID: store.InstanceUID(),
			AcceptedAt:         time.Date(2026, 5, 1, 0, 0, i+2, 0, time.UTC),
			ResetEpoch:         1,
			Sequence:           int64(i + 2),
			KeyID:              pin.KeyID,
		}, rootPriv)
		require.NoError(t, rErr)
		body, mErr := json.Marshal(localReceipt)
		require.NoError(t, mErr)
		rcEnv, sErr := db.SealRelayEnvelope(db.RelayEnvelope{
			Version:             db.RelayProtocolVersion,
			BindingUID:          bindingUID,
			ProjectUID:          project.UID,
			AuthorityUID:        rootUID,
			SenderInstanceUID:   rootUID,
			ReceiverInstanceUID: store.InstanceUID(),
			Epoch:               1,
			Sequence:            int64(i + 2),
			Stream:              db.RelayStreamReceipt,
			Path:                []string{rootUID},
			SourceUID:           env.SourceUID,
			SourceHash:          env.SourceHash,
			Body:                body,
		})
		require.NoError(t, sErr)
		localReceiptEnvs = append(localReceiptEnvs, rcEnv)
	}
	_, err = store.AcceptRelayDeliveries(ctx, bindingUID, db.RelayBatch{
		Stream:    db.RelayStreamReceipt,
		Envelopes: localReceiptEnvs,
	})
	require.NoError(t, err)

	installCheckpoint := func(rootEpoch, hopEpoch int64, opts ...db.RelayResetInstallOptions) {
		t.Helper()
		provBytes, mErr := json.Marshal(db.RootResetProvenance{
			Keys:     []db.RootKeyPin{pin},
			Receipts: []db.AttributionReceipt{rootReceipt},
			Entities: []db.EntityProvenance{{ProjectUID: project.UID, Kind: "issue", EntityUID: rootIssueUID, EventUID: rootEvent.EventUID}},
		})
		require.NoError(t, mErr)
		evBytes, mErr := json.Marshal([][]byte{rootEventBody})
		require.NoError(t, mErr)
		snap := db.RootResetSnapshot{
			Events:     evBytes,
			Entities:   []byte(`[]`),
			Provenance: provBytes,
			Artifacts:  []byte(`[]`),
		}
		snapUID, uErr := uid.New()
		require.NoError(t, uErr)
		manifest, sErr := db.SignRootResetManifest(db.RootResetManifest{
			Version:     1,
			ProjectUID:  project.UID,
			AuthorityUID: rootUID,
			KeyID:       pin.KeyID,
			ResetEpoch:  rootEpoch,
			SnapshotUID: snapUID,
		}, snap, rootPriv)
		require.NoError(t, sErr)
		translation := db.RelayResetTranslation{
			Authority: db.RelayHopAuthority{
				BindingUID:          bindingUID,
				ProjectUID:          project.UID,
				AuthorityUID:        rootUID,
				SenderInstanceUID:   rootUID,
				ReceiverInstanceUID: store.InstanceUID(),
				Epoch:               hopEpoch,
			},
			SnapshotUID:    snapUID,
			SnapshotDigest: manifest.SnapshotDigest,
		}
		require.NoError(t, store.InstallRelayReset(ctx, bindingUID, manifest, snap, translation, opts...))
	}

	installCheckpoint(2, 2, db.RelayResetInstallOptions{RootRollback: true})
	active, err = store.RelayRootRollbackActive(ctx, project.UID)
	require.NoError(t, err)
	require.True(t, active)

	cpMeta, err := store.RelayCheckpointMetadata(ctx, project.UID)
	require.NoError(t, err)
	require.Equal(t, int64(2), cpMeta.InstalledRootEpoch)
	require.Equal(t, int64(2), cpMeta.RollbackRootEpoch)
	require.Contains(t, cpMeta.InstalledReceiptUIDs, rootEvent.EventUID)
	require.Contains(t, cpMeta.InstalledEntities, db.RelayCheckpointEntity{Kind: "issue", EntityUID: rootIssueUID})

	// A subsequent ordinary checkpoint clears the active rollback state.
	installCheckpoint(3, 3)
	active, err = store.RelayRootRollbackActive(ctx, project.UID)
	require.NoError(t, err)
	require.False(t, active)
}
