// Package federationtest checks how a store shares projects between instances:
// moves between hubs, adoption, provenance and pushes. Its tests run the checks
// against SQLite and PostgreSQL.
package federationtest

import (
	"testing"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/dbtest/adoption"
)

// Scenarios are the checks that every backend must pass.
var Scenarios = []dbtest.Scenario{
	dbtest.CheckWithBackend("federated parked move recovery", checkFederatedParkedMoveRecovery, "IsFederationRetainedProject", "MaxEventID", "LeaveFederationReplica", "FederationBindingByProject", "CreateComment", "PendingFederationPushEvents", "PendingFederationPushStats", "ResetFederatedProjectIfNoPendingPush", "AdvanceFederationPushCursor", "ResetFederatedProject", "EventsByUIDs", "CommentsByIssue", "ProjectByUID", "ProjectAccessPolicy", "RestoreProject", "CreateIssue", "CreateProject", "CreateProjectWithUID", "EnableProjectFederation", "InsertRemoteEvents", "CreateLinkAndEvent", "MaterializeFederatedProject", "MoveIssueProject", "UpsertFederationBinding", "IssueByUID"),
	dbtest.CheckWithBackend("remote event batch insert", checkRemoteEventBatchInsert, "InsertRemoteEvents", "AdoptProjectIntoFederation", "MaterializeFederatedProject"),
	dbtest.Check("federation push disable waits for local work", checkFederationPushDisableWaitsForLocalWork, "CreateProject", "CreateIssue", "UpsertFederationBinding", "DisableFederationPushWhenSettled", "MaxLocalOriginEventID", "AdvanceFederationPushCursor", "UpsertClaimCache", "ApplyClaimStatus", "EnqueuePendingClaim", "RejectPendingClaim", "FederationBindingByProject", "IssueByID"),
	dbtest.Check("federation push disable refuses an external root", checkFederationPushDisableRefusesExternalRoot, "CreateProject", "CreateIssue", "CreateExternalRootBinding", "UpsertFederationBinding", "DisableFederationPushWhenSettled", "MaxLocalOriginEventID", "AdvanceFederationPushCursor", "FederationBindingByProject", "ExternalRootBindingByID"),
	dbtest.Check("federation push stop keeps unsent work", checkFederationPushStopKeepsUnsentWork, "CreateProject", "CreateIssue", "CreateComment", "UpsertFederationBinding", "PendingFederationPushStats", "MaxLocalOriginEventID", "AdvanceFederationPushCursor", "EnableFederationPush", "PendingFederationPushEvents"),
	dbtest.Check("federation push off reset", checkFederationPushOffReset, "AcknowledgeFederationPushEvents", "CreateProject", "CreateIssue", "CreateComment", "CreateLinkAndEvent", "UpsertFederationBinding", "MaxLocalOriginEventID", "AdvanceFederationPushCursor", "FederationBindingByProject", "CheckHeldFederationReset", "ResetFederatedProject", "InsertRemoteEvents", "MaterializeFederatedProject", "IssueByUID", "CommentsByIssue", "PendingFederationPushStats", "EnableFederationPush"),
	dbtest.Check("federation refresh keeps progress", checkFederationRefreshKeepsProgress, "CreateProject", "UpsertFederationBinding", "RefreshFederationBinding", "FederationBindingByProject"),
	dbtest.Check("federation push stop refuses an owed move", checkFederationPushStopRefusesOwedMove, "CreateProject", "CreateIssue", "MoveIssueProject", "UpsertFederationBinding", "MaxLocalOriginEventID", "AdvanceFederationPushCursor", "FederationBindingByProject"),
	dbtest.Check("federation bound actor replacement waits for work", checkFederationBoundActorReplacementWaitsForWork, "CreateProject", "CreateIssue", "ObserveCronRun", "AdoptProjectIntoFederation", "EnableFederationPush", "ReplaceFederationBoundActorWhenSettled", "MaxLocalOriginEventID", "AdvanceFederationPushCursor", "FederationBindingByProject", "UpsertFederationBinding"),
	dbtest.Check("adoption session features", checkAdoptionSessionFeatures, "CreateProject", "CreateIssue", "MoveIssueProject", "PutCronJob", "PutCronWorkflow", "ObserveCronRun", "AdoptProjectIntoFederation", "ProjectByID", "CronRun", "FederationBindingByProject", "EventsAfter", "MaxEventID"),
	dbtest.Check("federation metadata requires enabled hub", checkFederationMetadataRequiresEnabledHub, "CreateProject", "AdoptProjectIntoFederation", "ReadFederation"),
	dbtest.Check("federation metadata run sessions", checkFederationMetadataRunSessions),
	dbtest.Check("federation metadata zoned date after purge", checkFederationMetadataZonedDateAfterPurge, "CreateProject", "CreateIssue", "EnableProjectFederation", "PurgeIssue", "ReadFederation", "FederationBindingByProject"),
	dbtest.Check("federation metadata moved zoned date history", checkFederationMetadataMovedZonedDateHistory, "CreateProject", "CreateIssue", "EnableProjectFederation", "PatchIssueMetadata", "MoveIssueProject", "ReadFederation"),
	dbtest.Check("peer ingest committed events", checkPeerIngestCommittedEvents, "IngestFederationEvents"),
	dbtest.CheckWithBackend("native cron remote validation", checkNativeCronValidation),
	dbtest.CheckWithBackend("native cron adoption author", checkNativeCronAdoptionAuthor),
	dbtest.CheckWithBackend("federation repeated import", checkFederationRepeatedImport, "IngestFederationEvents", "AdoptProjectIntoFederation", "CommentsByIssue", "LabelsByIssue"),
	dbtest.CheckWithBackend("federation repeated import placement", checkFederationRepeatedImportPlacement, "IngestFederationEvents", "AdoptProjectIntoFederation", "ReadFederation", "LinksByIssue"),
	dbtest.CheckWithBackend("federation repeated import incoming links", checkFederationRepeatedImportIncomingLinks, "IngestFederationEvents", "AdoptProjectIntoFederation", "EditIssueAtomic", "LinkByEndpoints", "ReadyIssues"),
	dbtest.CheckWithBackend("federated move offline unlinked blocker", checkFederatedMoveOfflineUnlinkedCrossProjectBlocker, "IngestFederationEvents", "MoveIssueProject", "EditIssueAtomic"),
	dbtest.Check("federation acknowledge push", checkFederationAcknowledgePush, "AcknowledgeFederationPush", "AdoptProjectIntoFederation", "InsertRemoteEvents", "EventsAfter", "FederationBindingByProject", "MaxEventID"),
	dbtest.CheckWithBackend("federation import issue held elsewhere", checkFederationImportIssueHeldElsewhere, "IngestFederationEvents", "RemoveProject"),
	dbtest.CheckWithBackend("native cron federation", checkNativeCronFederation, "ReadFederation"),
	dbtest.CheckWithBackend("native cron push", checkNativeCronPush),
	dbtest.Check("native cron definitions", checkNativeCronDefinitions, "PutCronJob", "PutCronWorkflow", "CronJob", "CronWorkflow", "ListCronJobs", "ListCronWorkflows"),
	dbtest.Check("issue status federation intent", checkIssueStatusFederationIntent, "IngestFederationEvents", "MaterializeFederatedProject", "CreateIssue", "UpsertIssueSyncBinding"),
	dbtest.Check("federated move cron metadata", checkFederatedMoveCronMetadata, "DispatchRecurringCron", "IngestFederationEvents"),
	dbtest.CheckWithBackend("federated move guards", checkFederatedMoveGuards, "AdvanceFederationPushCursor", "ClaimExternalRootBinding", "CreateComment", "CreateExternalRootBinding", "CreateFederationEnrollment", "CreateIssue", "CreateProject", "CreateRecurrence", "DisableFederationPushWhenSettled", "EditIssue", "EnableProjectFederation", "FederationBindingByProject", "FederationEnrollmentTransactionFence", "IngestFederationEvents", "IssueByID", "LeaveFederationReplica", "MaterializeNext", "MaxEventID", "MoveIssueProject", "ProjectByID", "RecordFederationQuarantine", "RemoveProject", "ReplaceFederationBoundActorWhenSettled", "SkipFederationQuarantine", "UpsertFederationBinding", "UpsertImportMapping", "UpsertIssueSyncBinding"),
	dbtest.Check("federated former project identity cleanup", checkFederatedFormerProjectIdentityCleanup, "PurgeProject", "MergeProjects", "LeaveFederationReplica", "RemoveProject", "ResetFederatedProject"),
	dbtest.Check("federated former project identity adoption", checkFederatedFormerProjectIdentityAdoption, "AdoptProjectIntoFederation", "LeaveFederationReplica", "ResetFederatedProject"),
	dbtest.CheckWithBackend("federated receiver departing references", checkFederatedReceiverDepartingReferences, "InsertRemoteEvents", "MaterializeFederatedProject", "IssueByShortID", "CreateIssue", "PurgeIssue", "MergeProjects"),
	dbtest.Check("federated snapshot relocation boundaries", checkFederatedSnapshotRelocationBoundaries, "InsertRemoteEvents", "MaterializeFederatedProject", "UpsertImportMapping", "CreateExternalRootBinding", "ClaimExternalRootBinding"),
	dbtest.CheckWithBackend("federated baseline clock", checkFederatedBaselineClock, "RefreshProjectFederationBaseline", "PurgeIssue", "InsertRemoteEvents", "MaterializeFederatedProject"),
	dbtest.CheckWithBackend("federated snapshot relocates held issue", checkFederatedSnapshotRelocatesHeldIssue, "InsertRemoteEvents", "MaterializeFederatedProject", "RefreshProjectFederationBaseline"),
	dbtest.CheckWithBackend("federated scoped move apply", checkFederatedScopedMoveApply, "CreateProject", "CreateProjectWithUID", "CreateIssue", "CreateComment", "EnableProjectFederation", "UpsertFederationBinding", "IngestFederationEvents", "InsertRemoteEvents", "ReadFederation", "MaterializeFederatedProject", "PurgeResetCheck", "IssueByUID", "IssueByShortID", "CommentsByIssue"),
	dbtest.CheckWithBackend("federated moved issue current project reset", checkFederatedMovedIssueCurrentProjectReset, "IngestFederationEvents", "ReadFederation", "PurgeResetCheck"),
	dbtest.CheckWithBackend("federated move author baseline", checkFederatedMoveAuthorBaseline, "RewriteAuthorIdentity", "MoveIssueProject", "ReadFederation", "MaterializeFederatedProject"),
	dbtest.Check("federated move delivery", checkFederatedMoveDelivery, "IngestFederationEvents"),
	dbtest.Check("federated move reenrollment baseline", checkFederatedMoveReenrollmentBaseline, "AdvanceFederationPushCursor", "CreateProject", "CreateIssue", "EnableProjectFederation", "MoveIssueProject", "UpsertFederationBinding", "LeaveFederationReplica", "RemoveProject", "PurgeProject", "ReadFederation"),
	dbtest.Check("federated move acknowledgement retry", checkFederatedMoveAcknowledgementRetry, "IngestFederationEvents", "MoveIssueProject", "RevokeFederationEnrollment", "RemoveProject"),
	dbtest.Check("federated move snapshot authority", checkFederatedMoveSnapshotAuthority, "CreateProject", "CreateIssue", "CreateComment", "EnableProjectFederation", "CreateFederationEnrollment", "IngestFederationEvents", "MaterializeFederatedProject"),
	dbtest.Check("moved ordinary issue adoption", checkMovedOrdinaryIssueAdoption, "CreateProject", "CreateIssue", "MoveIssueProject", "AdoptProjectIntoFederation", "IssueByUID", "PendingFederationPushEvents"),
	dbtest.Check("federated cron run issue authority", checkFederatedCronRunIssueAuthority, "IngestFederationEvents", "MoveIssueProject", "ObserveCronRun"),
	dbtest.Check("federated reference batch authority", checkFederatedReferenceBatchAuthority, "IngestFederationEvents"),
	dbtest.Check("federated parent without reference controller", checkFederatedParentWithoutReferenceController, "IngestFederationEvents"),
	dbtest.Check("federated fresh current project authority", checkFederatedFreshCurrentProjectAuthority, "IngestFederationEvents", "MoveIssueProject"),
	dbtest.Check("federated partial not-enrolled ingest", checkFederatedPartialNotEnrolledIngest, "IngestFederationEvents", "AcknowledgeFederationPushEvents", "IsFederationEventAcknowledged", "MoveIssueProject"),
	dbtest.CheckWithBackend("federated overtaken move source leave", checkFederatedOvertakenMoveSourceLeave, "CreateIssue", "CreateComment", "MoveIssueProject", "InsertRemoteEvents", "MaterializeFederatedProject", "LeaveFederationReplica", "RemoveProject", "DisableFederationPushWhenSettled", "AdvanceFederationPushCursor", "ResetFederatedProjectIfNoPendingPush", "PendingFederationPushEvents", "PendingFederationPushStats", "EventsByUIDs", "FederationBindingByProject", "ReplaceFederationBoundActorWhenSettled"),
	dbtest.Check("federated move reset retained link", checkFederatedMoveResetRetainedLink, "CreateLinkAndEvent", "ResetFederatedProject", "ResetFederatedProjectIfNoPendingPush"),
	dbtest.Check("federated move source reset", checkFederatedMoveSourceReset, "ResetFederatedProject", "ResetFederatedProjectIfNoPendingPush"),
	dbtest.Check("federated move detached destination", checkFederatedMoveDetachedDestination, "LeaveFederationReplica", "MaterializeFederatedProject"),
	dbtest.Check("federated move purge former streams", checkFederatedMovePurgeFormerStreams, "PurgeIssue", "ReadFederation"),
	dbtest.Check("federated move replay access revision", checkFederatedMoveReplayAccessRevision, "IngestFederationEvents", "InsertRemoteEvents", "MaterializeFederatedProject"),
	dbtest.Check("federated move replay embedding artifacts", checkFederatedMoveReplayEmbeddingArtifacts, "IngestFederationEvents", "InsertRemoteEvents", "MaterializeFederatedProject"),
	dbtest.CheckWithBackend("federated move remote edit history", checkFederatedMoveRemoteEditHistory, "AdvanceFederationPushCursor", "CreateProject", "CreateIssue", "EditIssue", "EventsByUIDs", "MoveIssueProject", "InsertRemoteEvents", "MaterializeFederatedProject", "ResetFederatedProject", "UpsertFederationBinding", "IssueByUID", "ReadFederation"),
	dbtest.Check("federated move snapshot retained comment edit", checkFederatedMoveSnapshotRetainedCommentEdit, "CreateComment", "CreateFederationEnrollment", "CreateIssue", "CreateProject", "EnableProjectFederation", "IngestFederationEvents", "IssueByUID", "CommentsByIssue"),
	dbtest.Check("federated move snapshot comment from repeated import", checkFederatedMoveSnapshotCommentFromRepeatedImport, "CreateComment", "EditComment", "CreateFederationEnrollment", "CreateIssue", "CreateProject", "EnableProjectFederation", "IngestFederationEvents", "IssueByUID", "CommentsByIssue"),
	dbtest.CheckWithBackend("federated move authoring gates", checkFederatedMoveAuthoringGates, "MoveIssueProject", "SetRelayBindingConfig", "CreateRelayEnrollment", "InsertRemoteEvents"),
	dbtest.CheckWithBackend("federated issue move", checkFederatedIssueMove, "MoveIssueProject", "IngestFederationEvents", "InsertRemoteEvents", "ReadFederation", "MaterializeFederatedProject"),
	dbtest.Check("same hub move gates", checkSameHubMoveGates, "MoveIssueProject"),
	dbtest.CheckWithBackend("expired assignment federation replay", checkExpiredAssignmentFederationReplay),
	dbtest.Check("federation rejoin cron dependents", checkFederationRejoinCronDependents),
	dbtest.Check("federation rejoin reset retention", checkFederationRejoinResetRetention),
	dbtest.Check("private issues", checkPrivateIssues, "LocallyMovedIssues", "MoveIssueProject", "UpsertFederationBinding", "PendingFederationPushEvents", "MaterializeFederatedProject"),
	dbtest.Check("federation reset keeps local work", checkFederationResetKeepsLocalWork),
	dbtest.Check("federation rejoin move gate", checkFederationRejoinMoveGate),
	dbtest.Check("federation rejoin comment reply", checkFederationRejoinCommentReply, "KeepFederationCommentDependentLocal"),
	dbtest.Check("federation materializing event", checkFederationMaterializingEvent, "CreateProject", "CreateIssue", "UpsertFederationBinding", "MoveIssueProject", "PendingFederationPushEvents", "EventsAfter", "IsFederationEventAcknowledged", "AcknowledgeFederationPushEvents"),
	dbtest.Check("federation push snapshot runs", checkFederationPushSnapshotRuns, "CreateProject", "CreateIssue", "InsertRemoteEvent", "PendingFederationPushEvents"),
	dbtest.Check("federation ingest actor rebind retry", checkFederationIngestActorRebindRetry, "CommentsByIssue", "CreateFederationEnrollment", "CreateProject", "EnableProjectFederation", "EventsByUIDs", "IngestFederationEvents", "InsertRemoteEvent", "IssueByUID", "MaxEventID"),
	dbtest.Check("federation adoption after disconnect", checkFederationAdoptionAfterDisconnect, "AckRelayDeliveries", "AdoptProjectIntoFederation", "ApplyUpstreamAttribution", "CreateIssue", "CreateProject", "ExportAttribution", "ExportRelayState", "LeaveFederationReplica", "PendingRelayDeliveries", "PinRootAuthority", "RotateRootAuthority", "SetRelayBindingConfig", "UpsertFederationBinding"),
	dbtest.Check("empty federation attachment", checkEmptyFederationAttachment, "AdoptProjectIntoFederation", "CreateProjectAndEvent", "CreateIssue", "CreateRecurrence", "PatchProjectMetadata", "PendingFederationPushEvents", "EventsAfter", "ImportReplay"),
	dbtest.Check("root attribution", func(t *testing.T, store db.Storage) error {
		RunRelayAttribution(t, store)
		RunUpstreamAttribution(t, store)
		return nil
	}, "PinRootAuthority", "RootAuthority", "RecordRootAttribution", "ApplyUpstreamAttribution", "EntityAttribution", "AttributionReceiptsAfter", "ExportAttribution"),
	dbtest.CheckWithBackend("federated read pages", func(t *testing.T, store db.Storage, backend dbtest.Backend) error {
		checkFederatedReadPages(t, store, backend)
		return nil
	}, "ReadFederation"),
	dbtest.CheckWithBackend("federated quiet poll feed", func(t *testing.T, store db.Storage, backend dbtest.Backend) error {
		checkFederatedQuietPollFeed(t, store, backend)
		return nil
	}, "ReadFederation", "MoveIssueProject", "PurgeIssue"),
	dbtest.Check("archive and leave avoids relay debt", func(t *testing.T, store db.Storage) error {
		RunArchiveAndLeaveDoesNotCreateRelayDebt(t, store)
		return nil
	}, "CreateProject", "FederationBindingByProject", "LeaveFederationReplica", "PinRootAuthority", "RemoveProject", "SetRelayBindingConfig", "UpsertFederationBinding"),
	dbtest.CheckWithBackend("federation ingest NUL text", checkFederationIngestNULText, "CreateProject", "EnableProjectFederation", "IngestFederationEvents", "IssueByUID"),
	dbtest.CheckWithBackend("federation repeated import NUL actor", checkFederationRepeatedImportNULActor, "IngestFederationEvents"),
	dbtest.Check("federation spoke names", func(t *testing.T, store db.Storage) error { RunFederationSpokeNames(t, store); return nil }, "CreateProject", "RemoveProject", "PurgeProject", "CreateFederationEnrollment", "ListFederationSpokeNames", "SetFederationSpokeName", "ListFederationEnrollments", "ExportMeta", "ExportProjects", "ExportFederationEnrollments", "ImportReplay"),
	dbtest.Check("federation quarantine groups", checkFederationQuarantineGroups, "ActiveFederationQuarantine", "CreateIssue", "CreateProject", "DisableFederationPushWhenSettled", "FederationBindingByProject", "PendingFederationPushEvents", "PendingRelayDeliveries", "PinRootAuthority", "RecordFederationQuarantine", "ResetFederatedProjectIfNoPendingPush", "SetRelayBindingConfig", "SkipFederationQuarantine", "UpsertFederationBinding"),
	dbtest.Check("federation quarantine skip folds cursor", checkFederationQuarantineSkipFoldsCursor, "AcknowledgeFederationPushEvents", "CreateIssue", "CreateProject", "FederationBindingByProject", "RecordFederationQuarantine", "SkipFederationQuarantine", "UpsertFederationBinding"),
	dbtest.Check("federation rejoin local events", checkFederationRejoinLocalEvents, "FederationKeptIssue", "HasKeptFederationEvents", "KeepFederationEventLocal", "KeepFederationDependentLocal"),
	dbtest.Check("federation adoption project access", checkAdoptionPreservesProjectAccessPolicy, "AdoptProjectIntoFederation", "CreateProject", "CreateTeam", "ProjectAccessPolicy", "ProjectAccessRevision", "SetProjectAccessPolicy"),
	dbtest.CheckWithBackend("federation enrollment project export", checkProjectScopedRelayEnrollmentExportRoundTrip, "CreateAPIToken", "CreateProject", "CreateRelayEnrollment", "ExportFederationEnrollments", "ImportReplay", "PinRootAuthority", "UpsertFederationBinding"),
	dbtest.CheckWithBackend("adoption conflicting mappings", withAdoptionHelpers(adoption.ConflictingMappings), "ImportBatch", "IngestFederationEvents"),
	dbtest.CheckWithBackend("adoption sync mappings", withAdoptionHelpers(adoption.SyncMappings), "AdoptProjectIntoFederation", "IngestFederationEvents", "ImportBatch"),
	dbtest.CheckWithBackend("federation adoption moved close", withAdoptionHelpers(adoption.MovedClose), "MoveIssueProject", "EffectiveCloseMessages"),
	dbtest.CheckWithBackend("federation adoption synced close", checkAdoptionSyncedClose, "LeaveFederationReplica", "InsertRemoteEvents"),
	dbtest.CheckWithBackend("federation adoption rejoin reopened", checkAdoptionRejoin(true), "LeaveFederationReplica"),
	dbtest.CheckWithBackend("federation adoption rejoin reclosed", checkAdoptionRejoin(false), "LeaveFederationReplica"),
	dbtest.CheckWithBackend("federation adoption close rejoin", func(t *testing.T, source db.Storage, backend dbtest.Backend) error {
		return adoption.CloseRejoin(t, source, adoptionHelpers(backend).Push)
	}, "AdoptProjectIntoFederation", "IngestFederationEvents", "LeaveFederationReplica"),
	dbtest.CheckWithBackend("federation adoption closes", checkAdoptionCloses, "IngestFederationEvents", "AdoptProjectIntoFederation", "InsertRemoteEvents", "SearchFTS"),
}
