// Package relaytest checks how a store passes shared projects on through relays:
// enrollment, delivery, checkpoints, resets and embedding artifacts. Its tests
// run the checks against SQLite and PostgreSQL.
package relaytest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

// Scenarios are the checks that every backend must pass.
var Scenarios = []dbtest.Scenario{
	dbtest.Check("moved issue ordinary purge resets", checkMovedIssueOrdinaryPurgeResets, "MoveIssueProject", "PurgeIssue", "PurgeResetCheck"),
	dbtest.Check("moved issue adoption resets", checkMovedIssueAdoptionResets, "CreateProject", "CreateIssue", "MaxEventID", "MoveIssueProject", "EventsAfter", "AdoptProjectIntoFederation", "PurgeResetCheck"),
	dbtest.Check("relay ingress", func(t *testing.T, store db.Storage) error {
		RunRelayIngressAtomicity(t, store)
		RunRelayRejectsIssueMoves(t, store)
		return nil
	}, "AcceptRelayDeliveries", "CreateAPIToken", "CreateIssue", "CreateProject", "CreateRelayEnrollment", "IssueByUID", "LinksByIssue", "MaterializeFederatedProject", "PinRootAuthority", "SetRelayBindingConfig", "UpsertFederationBinding"),
	dbtest.Check("relay topology", func(t *testing.T, store db.Storage) error { RunRelayTopology(t, store); return nil }, "SetRelayBindingConfig"),
	dbtest.Check("relay enrollment", func(t *testing.T, store db.Storage) error { RunRelayEnrollmentScope(t, store); return nil }, "CreateRelayEnrollment"),
	dbtest.CheckWithBackend("relay cross-project boundary", func(t *testing.T, store db.Storage, backend dbtest.Backend) error {
		RunRelayCrossProjectBoundary(t, store, backend)
		return nil
	}, "AcceptRelayDeliveries", "AckRelayDeliveries", "AdoptProjectIntoFederation", "AuthorizeFederationToken", "CheckRelayProjectLinks", "CloseIssueWithEvents", "CreateAPIToken", "CreateIssue", "CreateLink", "CreateLinkAndEvent", "CreateProject", "CreateProjectWithUID", "CreateRelayEnrollment", "CreateTeam", "DeleteLinkAndEvent", "EditIssueAtomic", "EventsAfter", "FederationBindingByProject", "InstanceUID", "IssueByID", "IssueByUID", "LinkByID", "LinksByIssue", "MoveIssueProject", "ParentOf", "PendingRelayDeliveries", "PinRootAuthority", "ProjectAccessPolicy", "ProjectByID", "ProjectByUID", "RemoveProject", "RootAuthority", "SetProjectAccessPolicy", "SetRelayBindingConfig", "UpsertFederationBinding"),
	dbtest.CheckWithBackend("relay archived source restoration", checkRelayArchivedSourceRestoration),
	dbtest.Check("relay archived peer reconnect", checkRelayArchivedPeerReconnect),
	dbtest.CheckWithBackend("relay cross-link reset history", func(t *testing.T, store db.Storage, backend dbtest.Backend) error {
		RunRelayCrossLinkResetHistory(t, store, backend)
		return nil
	}),
	dbtest.CheckWithBackend("relay direct spoke migration", func(t *testing.T, store db.Storage, backend dbtest.Backend) error {
		RunRelayDirectSpokeMigration(t, store, backend)
		return nil
	}),
	dbtest.CheckWithBackend("relay checkpoint capacity", func(t *testing.T, _ db.Storage, backend dbtest.Backend) error {
		RunRelayCheckpointCapacity(t, backend)
		return nil
	}, "CreateAPIToken", "CreateIssue", "CreateProject", "CreateRelayEnrollment", "ListFederationEnrollments", "PinRootAuthority", "UpsertFederationBinding"),
	dbtest.Check("relay checkpoint status bounds encoded actor", func(t *testing.T, store db.Storage) error {
		RunRelayCheckpointStatusBoundsEncodedActor(t, store)
		return nil
	}, "AckRelayDeliveries", "CreateAPIToken", "CreateIssue", "CreateProject", "CreateRelayEnrollment", "PendingRelayDeliveries", "PinRootAuthority", "UpsertFederationBinding"),
	dbtest.CheckWithBackend("relay checkpoint admission matches reset", func(t *testing.T, _ db.Storage, backend dbtest.Backend) error {
		RunRelayCheckpointAdmissionMatchesReset(t, backend)
		return nil
	}, "AckRelayDeliveries", "CreateAPIToken", "CreateIssue", "CreateProject", "CreateRelayEnrollment", "PendingRelayDeliveries", "PinRootAuthority", "UpsertFederationBinding"),
	dbtest.CheckWithBackend("relay named evidence cache", func(t *testing.T, store db.Storage, backend dbtest.Backend) error {
		RunRelayNamedEvidenceCache(t, store, backend)
		return nil
	}, "CreateAPIToken", "CreateIssue", "CreateProject", "CreateRelayEnrollment", "InsertRemoteEvents", "PinRootAuthority", "RenameProject", "UpsertFederationBinding"),
	dbtest.Check("relay ingest returns local issue ids", func(t *testing.T, store db.Storage) error {
		RunRelayIngestReturnsLocalIssueIDs(t, store)
		return nil
	}, "AcceptRelayDeliveries", "CreateAPIToken", "CreateProject", "CreateRelayEnrollment", "IssueByUID", "PinRootAuthority", "UpsertFederationBinding"),
	dbtest.Check("legacy relay admission", func(t *testing.T, store db.Storage) error {
		RunLegacyRelayAdmission(t, store)
		RunLegacyRelayParentUIDCollision(t, store)
		return nil
	}, "IngestFederationEvents", "CreateRelayEnrollment", "RevokeFederationEnrollment"),
	dbtest.Check("relay cross project removal", func(t *testing.T, store db.Storage) error { RunRelayCrossProjectRemoval(t, store); return nil }),
	dbtest.CheckWithBackend("relay event release peer access", func(t *testing.T, store db.Storage, backend dbtest.Backend) error {
		RunRelayEventReleasePeerAccess(t, store, backend)
		return nil
	}),
	dbtest.Check("relay offers legacy ingested events", func(t *testing.T, store db.Storage) error {
		RunRelayOffersLegacyIngestedEvents(t, store)
		return nil
	}, "IngestFederationEvents", "PendingRelayDeliveries", "PatchIssueMetadata"),
	dbtest.Check("relay receipt replacement", func(t *testing.T, store db.Storage) error {
		RunRelayReceiptReplacement(t, store)
		return nil
	}, "AcceptRelayDeliveries", "ApplyUpstreamAttribution"),
	dbtest.Check("relay rewind", func(t *testing.T, store db.Storage) error {
		RunRelayRewind(t, store)
		return nil
	}, "RelayAcknowledgedThrough", "RewindRelayDeliveries", "FederationBindingByProject", "PendingRelayDeliveries", "AckRelayDeliveries"),
	dbtest.Check("relay delivery", func(t *testing.T, store db.Storage) error {
		RunRelayOutboxAtomicity(t, store)
		seen := 0
		for record, err := range store.ExportRelayState(t.Context()) {
			require.NoError(t, err)
			require.NoError(t, db.ValidateRelayDeliveryRecord(record))
			seen++
		}
		require.Positive(t, seen)
		return nil
	}, "PendingRelayDeliveries", "AckRelayDeliveries", "ExportRelayState"),
	dbtest.Check("relay link boundary keeps same-project effects", func(t *testing.T, store db.Storage) error {
		RunRelayLinkBoundaryKeepsSameProjectEffects(t, store)
		return nil
	}, "AcceptRelayDeliveries", "CreateAPIToken", "CreateIssue", "CreateProject", "CreateRelayEnrollment", "DeleteLinkAndEvent", "IngestFederationEvents", "IssueByUID", "LinksByIssue", "MaterializeFederatedProject", "PinRootAuthority", "RevokeFederationEnrollment", "UpsertFederationBinding"),
	dbtest.Check("link server boundary", func(t *testing.T, store db.Storage) error {
		RunLinkServerBoundary(t, store)
		return nil
	}, "CreateProject", "CreateIssue", "CreateLinkAndEvent", "EditIssueAtomic", "EventsAfter", "IssueByID", "LinksByIssue", "UpsertFederationBinding"),
	dbtest.Check("relay link boundary follows active grants", func(t *testing.T, store db.Storage) error {
		RunRelayLinkBoundaryFollowsActiveGrants(t, store)
		return nil
	}, "CreateAPIToken", "CreateIssue", "CreateLinkAndEvent", "CreateProject", "CreateRelayEnrollment", "IngestFederationEvents", "LinksByIssue", "MaterializeFederatedProject", "PinRootAuthority", "RevokeFederationEnrollment", "UpsertFederationBinding"),
	dbtest.Check("relay deferred link guard outlives binding", func(t *testing.T, store db.Storage) error {
		RunRelayDeferredLinkGuardOutlivesBinding(t, store)
		return nil
	}, "AcceptRelayDeliveries", "CreateAPIToken", "CreateIssue", "CreateProject", "CreateRelayEnrollment", "LinksByIssue", "MaterializeFederatedProject", "PinRootAuthority", "RevokeFederationEnrollment", "UpsertFederationBinding"),
	dbtest.Check("root key rotation", func(t *testing.T, store db.Storage) error {
		RunRootKeyRotation(t, store)
		return nil
	}, "RotateRootAuthority", "RootAuthorityKey", "RootKeyTransitions"),
	dbtest.CheckWithBackend("federated pulled move apply reset", checkFederatedPulledMoveApplyReset, "InsertRemoteEvents", "MaterializeFederatedProject", "PurgeResetCheck", "IssueByShortID"),
	dbtest.Check("federated move reset after acknowledged source leave", checkFederatedMoveResetAfterAcknowledgedSourceLeave, "CreateIssue", "CreateComment", "MoveIssueProject", "AdvanceFederationPushCursor", "LeaveFederationReplica", "ResetFederatedProject", "ResetFederatedProjectIfNoPendingPush", "EventsByUIDs"),
	dbtest.CheckWithBackend("project purge removes relay metadata", func(t *testing.T, store db.Storage, backend dbtest.Backend) error {
		RunProjectPurgeRemovesRelayMetadata(t, store, backend)
		return nil
	}, "CreateProject", "ExportAttribution", "ExportMeta", "ExportProjects", "ExportEvents", "ImportReplay", "LeaveFederationReplica", "PinRootAuthority", "PurgeProject", "RemoveProject", "RotateRootAuthority", "SetRelayBindingConfig", "UpsertFederationBinding"),
	dbtest.CheckWithBackend("project merge removes relay metadata", func(t *testing.T, store db.Storage, backend dbtest.Backend) error {
		RunProjectMergeRemovesRelayMetadata(t, store, backend)
		return nil
	}, "CreateProject", "ExportAttribution", "ExportMeta", "ExportProjects", "ExportEvents", "ImportReplay", "LeaveFederationReplica", "MergeProjects", "PinRootAuthority", "RotateRootAuthority", "SetRelayBindingConfig", "UpsertFederationBinding"),
	dbtest.Check("archived detached relay metadata retains root keys", func(t *testing.T, store db.Storage) error {
		RunArchivedDetachedRelayMetadataRetainsRootKeys(t, store)
		return nil
	}, "CreateProject", "ExportAttribution", "LeaveFederationReplica", "PinRootAuthority", "RemoveProject", "RotateRootAuthority", "SetRelayBindingConfig", "UpsertFederationBinding"),
	dbtest.CheckWithBackend("archived detached receipt export retains root keys", func(t *testing.T, store db.Storage, backend dbtest.Backend) error {
		RunArchivedDetachedReceiptExport(t, store, backend)
		return nil
	}, "ApplyUpstreamAttribution", "CreateIssue", "CreateProject", "ExportAttribution", "ImportReplay", "LeaveFederationReplica", "PinRootAuthority", "RemoveProject", "UpsertFederationBinding"),
	dbtest.Check("ArtifactIssueMovePreservesPortableBytes", run(RunArtifactIssueMovePreservesPortableBytes)),
	dbtest.Check("ArtifactIssuePurge", run(RunArtifactIssuePurge)),
	dbtest.Check("ArtifactIssuePurgeAfterMove", run(RunArtifactIssuePurgeAfterMove)),
	dbtest.Check("ArtifactManifestAcknowledgedPrefix", run(RunArtifactManifestAcknowledgedPrefix)),
	dbtest.Check("ArtifactManifestBootstrap", run(RunArtifactManifestBootstrap)),
	dbtest.Check("ArtifactManifestDownload", run(RunArtifactManifestDownload)),
	dbtest.Check("ArtifactManifestOfferBounds", run(RunArtifactManifestOfferBounds)),
	dbtest.Check("ArtifactManifestOutgoingBootstrap", run(RunArtifactManifestOutgoingBootstrap)),
	dbtest.Check("ArtifactManifestStaging", run(RunArtifactManifestStaging)),
	dbtest.Check("ArtifactPopulatedAdoption", run(RunArtifactPopulatedAdoption)),
	dbtest.Check("ArtifactRelayOutbox", run(RunArtifactRelayOutbox)),
	dbtest.Check("ArtifactResetInstallation", run(RunArtifactResetInstallation)),
	dbtest.Check("ArtifactSignedResetManifests", run(RunArtifactSignedResetManifests)),
	dbtest.Check("ArtifactStagingByteBudget", run(RunArtifactStagingByteBudget)),
	dbtest.CheckWithBackend("ArtifactStagingExpiryRetry", runWithBackend(RunArtifactStagingExpiryRetry)),
	dbtest.Check("CreateRelayResetAfterCompaction", run(RunCreateRelayResetAfterCompaction), "CreateRelayReset"),
	dbtest.Check("DownstreamCannotForgeRootEmbeddingProducer", run(RunDownstreamCannotForgeRootEmbeddingProducer)),
	dbtest.Check("EmbeddingArtifactPruning", run(RunEmbeddingArtifactPruning)),
	dbtest.Check("EmbeddingArtifactStorage", run(dbtest.RunEmbeddingArtifactStorage)),
	dbtest.Check("EmbeddingProducerConfigurationValidation", run(RunEmbeddingProducerConfigurationValidation)),
	dbtest.Check("EmbeddingProducerIngressOwnership", run(RunEmbeddingProducerIngressOwnership)),
	dbtest.Check("EmbeddingProducerRootOwnership", run(RunEmbeddingProducerRootOwnership)),
	dbtest.Check("EmbeddingProducerRootPropagation", run(RunEmbeddingProducerRootPropagation)),
	dbtest.Check("FederationClaimCleanupUpdatesSnapshot", run(RunFederationClaimCleanupUpdatesSnapshot)),
	dbtest.Check("ForwardCompactedRelayCheckpointPostCheckpointIngress", run(RunForwardCompactedRelayCheckpointPostCheckpointIngress)),
	dbtest.Check("RelayAuthorityDepth", run(RunRelayAuthorityDepth)),
	dbtest.Check("RelayDownstreamOrigin", run(RunRelayDownstreamOrigin)),
	dbtest.Check("RelayEnrollmentBootstrap", run(RunRelayEnrollmentBootstrap)),
	dbtest.Check("RelayEnrollmentBootstrapCompactedArtifacts", run(RunRelayEnrollmentBootstrapCompactedArtifacts)),
	dbtest.Check("RelayFreshTargetPolicyEpoch", run(RunRelayFreshTargetPolicyEpoch)),
	dbtest.Check("RelayIngestValidatesCronReplay", run(RunRelayIngestValidatesCronReplay)),
	dbtest.Check("RelayIngressClaimLifecycle", run(RunRelayIngressClaimLifecycle)),
	dbtest.Check("RelayLegacyCachedResetPrivacy", run(RunRelayLegacyCachedResetPrivacy)),
	dbtest.Check("RelayLegacyGrantIsolation", run(RunRelayLegacyGrantIsolation)),
	dbtest.Check("RelayLocalDetach", run(RunRelayLocalDetach)),
	dbtest.Check("RelayOfflineIntent", run(runRelayOfflineIntents)),
	dbtest.Check("RelayParentCredentialCanExpire", run(RunRelayParentCredentialExpiration)),
	dbtest.CheckWithBackend("RelayResetCarriesCronDefinitions", runWithBackend(RunRelayResetCarriesCronDefinitions)),
	dbtest.Check("RelayResetForwardsToActiveDownstream", run(RunRelayResetForwardsToActiveDownstream)),
	dbtest.Check("RelayResetPreparesForSuspendedDownstream", run(RunRelayResetPreparesForSuspendedDownstream)),
	dbtest.Check("RelayResetRecoveryDelivery", run(RunRelayResetRecoveryDelivery)),
	dbtest.Check("RelayResetRefreshSupersedesArtifactOffers", run(RunRelayResetRefreshSupersedesArtifactOffers)),
	dbtest.Check("RelayResetRepeatedBeforeDownstreamActivation", run(RunRelayResetRepeatedBeforeDownstreamActivation)),
	dbtest.Check("RelayResetSupersedesArtifactOffers", run(RunRelayResetSupersedesArtifactOffers)),
	dbtest.Check("RelayRevocationPrunesBindingState", run(RunRelayRevocationPrunesBindingState)),
	dbtest.Check("RelayRevokedOutboxLifecycle", run(RunRelayRevokedOutboxLifecycle)),
	dbtest.Check("RelayRootAcceptanceParent", run(RunRelayRootAcceptanceParent)),
	dbtest.Check("RelayRootAcceptanceStatus", run(RunRelayRootAcceptanceStatus)),
	dbtest.CheckWithBackend("RelayRootCheckpointLaterBoundary", runWithBackend(RunRelayRootCheckpointLaterBoundary)),
	dbtest.Check("RelayUpstreamLocalAuthority", run(RunRelayUpstreamLocalAuthority)),
	dbtest.Check("ResetFederatedProjectIgnoresRejectedPendingClaims", run(RunFederationResetIgnoresRejectedPendingClaims)),
	dbtest.Check("ResetFederatedProjectKeepsRecurrence", run(RunFederationResetKeepsRecurrence)),
	dbtest.Check("RootKeyRepin", run(RunRootKeyRepin)),
	dbtest.Check("RootKeyRotationReplicaAuthority", run(RunRootKeyRotationReplicaAuthority)),
	dbtest.Check("RootNativeAttribution", run(RunRootNativeAttribution)),
	dbtest.Check("RootSigningKeyUnavailable", run(RunRootSigningKeyUnavailable)),
	dbtest.Check("RelayPushHoldsStorage", run(RunRelayPushHoldsStorage),
		"AbsorbHeldRelayOutboxEvents",
		"ActiveRelayPushHolds",
		"DeferRelayOutboxGroup",
		"HasSendableRelayOutboxEvents",
		"HoldRelayPushQuarantine",
		"ReopenedRelayIssuesAfter",
	),
	dbtest.Check("RelayRecoveryStorage", run(RunRelayRecoveryStorage),
		"RecordRelayCheckpointOmissions",
		"RecordRelayPendingReplacementRootEpoch",
		"RelayBindingCursorState",
		"RelayCheckpointMetadata",
		"RelayOutboxDigestAt",
		"RelayPendingReplacementRootEpoch",
		"RelayRootRollbackActive",
		"RelayRootRollbackState",
		"RewindRelayArtifactDeliveries",
	),
	dbtest.Check("SignedRelayResetCommitments", run(RunSignedRelayResetCommitments), "InstallRelayReset"),
}

// run adapts a check that reports its failures itself.
func run(check func(*testing.T, db.Storage)) func(*testing.T, db.Storage) error {
	return func(t *testing.T, store db.Storage) error {
		check(t, store)
		return nil
	}
}

func runWithBackend(check func(*testing.T, db.Storage, dbtest.Backend)) func(*testing.T, db.Storage, dbtest.Backend) error {
	return func(t *testing.T, store db.Storage, backend dbtest.Backend) error {
		check(t, store, backend)
		return nil
	}
}

func runRelayOfflineIntents(t *testing.T, store db.Storage) {
	RunRelayOfflineIntent(t, store)
	RunRelayReconnectOfflineIntent(t, store)
}

// compactHistory removes the events of a project, as compaction does.
func compactHistory(ctx context.Context, store db.Storage, projectID int64) error {
	return exec(ctx, store, `DELETE FROM events WHERE project_id=$1`, projectID)
}

// exec changes stored rows directly. Both stores accept numbered parameters.
func exec(ctx context.Context, store db.Storage, query string, args ...any) error {
	_, err := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}).ExecContext(ctx, query, args...)
	return err
}
