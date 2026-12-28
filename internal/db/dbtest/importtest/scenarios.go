// Package importtest checks how a store imports issues from other tools and
// replays the records of an export. Its tests run the checks against SQLite and
// PostgreSQL.
package importtest

import "go.kenn.io/kata/internal/db/dbtest"

// Scenarios are the checks that every backend must pass.
var Scenarios = []dbtest.Scenario{
	dbtest.CheckWithBackend("argv compatibility stored reads", checkArgvCompatStoredReads, "CreateProject", "PutCronWorkflow", "CronWorkflow", "CronWorkflowMetadata", "ListCronWorkflows", "ListCronWorkflowCatalog", "PutCronJob", "ObserveCronRun"),
	dbtest.CheckWithBackend("argv retained materialization", checkArgvCompatRetainedMaterialization, "CreateProject"),
	dbtest.Check("argv pull null workflow shape", checkArgvCompatPullNullShape, "CreateProject", "EnableProjectFederation", "PutCronWorkflow", "ReadFederation"),
	dbtest.Check("argv compatibility remote rollback", checkArgvCompatRemoteRollback, "CreateProject", "EnableProjectFederation", "UpsertFederationBinding", "FederationBindingByProject", "EventsByUIDs", "MaxEventID", "InsertRemoteEvents", "IngestFederationEvents"),
	dbtest.CheckWithBackend("argv owner restore supported winner", checkArgvOwnerRestoreSupportedWinner),
	dbtest.CheckWithBackend("argv job workflow admission", checkArgvJobWorkflowAdmission),
	dbtest.CheckWithBackend("argv snapshot held revision", checkArgvSnapshotHeldRevision, "CreateProject", "PutCronWorkflow", "PutCronJob", "ObserveCronRun", "EventsByUIDs", "CronWorkflow", "ListCronWorkflows", "ListCronWorkflowCatalog"),
	dbtest.CheckWithBackend("argv projection repair", checkArgvProjectionRepair, "CreateProject"),
	dbtest.CheckWithBackend("argv federation negotiation and reset protection", checkArgvNegotiationAndResetProtection, "CreateProject", "EnableProjectFederation", "PutCronWorkflow", "PutCronJob", "ReadFederation", "IngestFederationEvents", "ResetFederatedProject", "ResetFederatedProjectIfNoPendingPush"),
	dbtest.Check("move snapshot project scope", checkMoveSnapshotProjectScope, "CreateIssue", "CreateProject", "CreateLink", "EnableProjectFederation", "MoveIssueProject", "EventsAfter"),
	dbtest.Check("move snapshot reply project scope", checkMoveSnapshotReplyProjectScope, "CreateIssue", "CreateProject", "CreateComment", "CreateLink", "EnableProjectFederation", "MoveIssueProject", "EventsAfter", "PurgeIssue"),
	dbtest.Check("comment snapshot marks purged reply target removed", checkCommentSnapshotPurgedReplyTarget, "CreateComment", "CreateIssue", "CreateProject", "PurgeIssue", "ReadCommentGraph"),
	dbtest.Check("external import updates deleted issues", checkImportDeletedIssue, "CreateProject", "ImportBatch", "ImportMappingBySource", "SoftDeleteIssue", "RestoreIssue", "CommentsByIssue", "IssueByID"),
	dbtest.Check("external import derived status", checkImportDerivedStatus, "CreateProject", "ImportBatch", "ImportMappingBySource", "IssueByID", "EditIssue"),
	dbtest.Check("external import status expiry after mode switch", checkImportStatusCloseClearsAssignmentExpiry, "ClaimOwner", "CreateProject", "EventsAfter", "ExpireAssignments", "ImportBatch", "ImportMappingBySource", "IssueByID"),
	dbtest.Check("external import status observation acknowledgement", checkImportStatusObservationAcknowledgement, "CreateProject", "ImportBatch", "ImportMappingBySource", "IssueByID", "ReopenIssue"),
	dbtest.Check("external import occurrence clears close", checkImportOccurrenceClearsClose, "CloseIssue", "EditIssue", "ImportBatch"),
	dbtest.Check("external import status keeps local closure", checkImportStatusKeepsLocalClosure, "CloseIssueWithEvents", "CreateProject", "ImportBatch", "ImportMappingBySource", "IssueByID"),
	dbtest.Check("external import keeps source actors in a relayed project", checkImportRelayActor, "CommentsByIssue", "CreateProject", "ImportBatch", "ImportMappingBySource", "IssueByID", "PinRootAuthority", "SetRelayBindingConfig", "UpsertFederationBinding"),
	dbtest.Check("external import local activity", checkImportLocalActivity, "CreateProject", "ImportBatch", "ImportMappingBySource", "IssueByID", "CreateComment", "EditIssueAtomic", "EditIssue", "ReopenIssue"),
	dbtest.Check("external import presentation labels stale replay", checkImportPresentationLabelStaleReplay, "CreateProject", "ImportBatch", "ImportMappingBySource", "IssueByID", "LabelsByIssue", "EditIssue"),
	dbtest.Check("external import presentation labels", checkImportPresentationLabels, "CreateProject", "ImportBatch", "ImportMappingBySource", "IssueByID", "LabelsByIssue", "AddLabel", "RemoveLabelAndEvent", "EditIssue"),
	dbtest.Check("external import lifecycle", checkExternalImportLifecycle, "AddLabel", "ClaimIssueSyncBinding", "CommentsByIssue", "CreateLink", "CreateProject", "EventsAfter", "ImportBatch", "ImportMappingBySource", "IssueByID", "LabelsByIssue", "LinkByEndpoints", "LinkByID", "ListIssues", "UpsertFederationBinding", "UpsertIssueSyncBinding"),
	dbtest.Check("external import edge cases", checkExternalImportEdgeCases, "CommentsByIssue", "CreateLink", "CreateProject", "EditIssue", "ImportBatch", "ImportMappingBySource", "IssueByID", "LinkByEndpoints", "LinkByID", "UpsertFederationBinding"),
	dbtest.Check("beads reimport", checkBeadsReimport, "CreateProject", "ImportBatch", "ImportMappingBySource", "CreateLink", "LinkByEndpoints", "DeleteLinkByID", "LinkByID", "ParentOf"),
	dbtest.Check("external import parent cycle", checkImportParentCycle, "CreateLink", "CreateProject", "DeleteLinkByID", "ImportBatch", "ImportMappingBySource", "IssueByID", "LinkByEndpoints", "LinkByID", "MaxEventID"),
	dbtest.Check("beads reimport blockers", checkBeadsReimportBlockers, "CreateProject", "ImportBatch", "ImportMappingBySource", "LinkByEndpoints", "DeleteLinkByID", "IssueByID", "UpsertImportMapping"),
	dbtest.Check("external import parent swap", checkImportParentSwap, "CreateProject", "ImportBatch", "ImportMappingBySource", "LinkByEndpoints"),
	dbtest.Check("external import comment timestamp precision", checkImportCommentTimestampPrecision, "CommentsByIssue", "CreateProject", "EventsAfter", "ImportBatch", "ImportMappingBySource"),
	dbtest.Check("external import assignment expiry", checkExternalImportAssignmentExpiry, "ClaimOwner", "CreateProject", "EventsAfter", "ExpireAssignments", "ImportBatch", "ImportMappingBySource", "IssueByID"),
	dbtest.Check("external import source owns owner", checkImportSourceOwnsOwner, "ClaimOwner", "CreateComment", "CreateProject", "EventsAfter", "ImportBatch", "ImportMappingBySource", "IssueByID"),
	dbtest.Check("snapshot replay extended state", checkSnapshotReplayExtendedState, "ActiveFederationQuarantine", "CommentsByIssue", "ExportExternalFieldMappings", "ExportExternalFieldStates", "ExportExternalRootBindings", "ExportImportMappings", "ExportProjectPurgeLog", "ExportPurgeLog", "ExportSequences", "FederationBindingByProject", "FederationSyncStatusByProject", "GetRecurrenceByUID", "ImportReplay", "IssueByUID", "LabelsByIssue", "ListFederationEnrollments", "ListPendingClaimRequests", "ProjectAliases", "ProjectByUID"),
	dbtest.Check("snapshot replay rejects malformed retained status scan", checkSnapshotReplayRejectsMalformedRetainedStatusScan, "ImportReplay", "CreateProject", "ProjectByUID"),
	dbtest.Check("snapshot replay preserves published content revisions", checkSnapshotReplayPreservesPublishedRevision, "ImportReplay", "IssueByID", "IssueSyncBindingByID", "ImportMappingBySource"),
	dbtest.Check("snapshot replay rejects invalid external root frontiers", checkSnapshotReplayRejectsInvalidExternalRootFrontiers, "ImportReplay", "ProjectByUID"),
	dbtest.Check("snapshot replay rejects invalid binding mappings", checkSnapshotReplayRejectsInvalidBindingMappings, "ImportReplay", "ProjectByUID"),
	dbtest.Check("snapshot replay rejects duplicate field mapping identities", checkSnapshotReplayRejectsDuplicateFieldMappingIdentities, "ImportReplay", "ProjectByUID"),
	dbtest.Check("snapshot replay preserves submicrosecond field mapping identities", checkSnapshotReplayPreservesSubmicrosecondFieldMappingIdentities, "ExternalFieldStates", "ExternalRootBindingByIssue", "ImportReplay", "IssueByUID", "ListExternalFieldMappings"),
	dbtest.Check("snapshot replay compatibility options", checkSnapshotReplayCompatibilityOptions, "EventsByUIDs", "ImportReplay", "ListPendingClaimRequests", "ProjectByUID"),
	dbtest.Check("snapshot replay preserves historical project names", checkSnapshotReplayHistoricalProjectName, "EventsAfter", "ImportReplay", "ProjectByUID"),
	dbtest.Check("snapshot replay rejects unsafe historical project names", checkSnapshotReplayUnsafeHistoricalProjectName, "ImportReplay", "ListProjects"),
	dbtest.Check("snapshot replay atomic rejection", checkSnapshotReplayAtomicRejection, "CreateProject", "ImportReplay", "ListProjects", "ProjectByUID", "SystemProject"),
	dbtest.CheckWithBackend("snapshot replay project envelopes", checkSnapshotReplayProjectEnvelopes, "CreateIssue", "CreateLink", "CreateProject", "ExportComments", "ExportEvents", "ExportFederationBindings", "ExportFederationEnrollments", "ExportFederationQuarantine", "ExportFederationSyncStatus", "ExportImportMappings", "ExportIssueClaims", "ExportIssueLabels", "ExportIssueSyncBindings", "ExportIssueSyncStatus", "ExportIssues", "ExportLinks", "ExportMeta", "ExportPendingClaimRequests", "ExportProjectAliases", "ExportProjectPurgeLog", "ExportProjects", "ExportPurgeLog", "ExportRecurrences", "ExportSequences", "ImportMappingBySource", "ImportReplay", "LinkByEndpoints", "LinkByID", "UpsertImportMapping"),
	dbtest.CheckWithBackend("snapshot merge external roots", checkSnapshotMergeExternalRoots, "CreateExternalRootBinding", "CreateIssue", "CreateProject", "ExportComments", "ExportEvents", "ExportExternalFieldMappings", "ExportExternalFieldStates", "ExportExternalRootBindings", "ExportFederationBindings", "ExportFederationEnrollments", "ExportFederationQuarantine", "ExportFederationSyncStatus", "ExportImportMappings", "ExportIssueClaims", "ExportIssueLabels", "ExportIssueSyncBindings", "ExportIssueSyncStatus", "ExportIssues", "ExportLinks", "ExportMeta", "ExportPendingClaimRequests", "ExportProjectAliases", "ExportProjectPurgeLog", "ExportProjects", "ExportPurgeLog", "ExportRecurrences", "ExportSequences", "ExternalFieldStates", "ExternalRootBindingByIssue", "ImportReplay", "IssueByUID", "ListExternalFieldMappings", "PauseExternalRootBinding", "ProjectByUID", "UpsertExternalFieldMapping", "UpsertImportMapping"),
}
