// Package externaltest checks how a store links issues to an outside tracker and
// records what a sync did. Its tests run the checks against SQLite and
// PostgreSQL.
package externaltest

import "go.kenn.io/kata/internal/db/dbtest"

// Scenarios are the checks that every backend must pass.
var Scenarios = []dbtest.Scenario{
	dbtest.Check("issue_sync_expected_binding", checkIssueSyncExpectedBinding, "CreateProject", "UpsertIssueSyncBinding"),
	dbtest.Check("issue sync distinct providers", checkIssueSyncDistinctProviders, "CreateProject", "UpsertIssueSyncBinding", "IssueSyncBindingByProjectProvider", "IssueSyncStatusByBinding", "DisableIssueSyncBindingByID", "IssueSyncBindingByID", "CreateIssue", "UpsertImportMapping", "CloseIssue", "ReopenIssue"),
	dbtest.Check("issue sync lifecycle", checkIssueSyncLifecycle, "ClaimIssueSyncBinding", "CreateProject", "DisableIssueSyncBindingByID", "IssueSyncBindingByID", "IssueSyncStatusByBinding", "ListDueIssueSyncBindings", "NextIssueSyncDue", "RecordIssueSyncError", "RecordIssueSyncSuccess", "RefreshIssueSyncBinding", "RenewIssueSyncClaim", "UpsertIssueSyncBinding"),
	dbtest.Check("notion_sync", checkNotionSyncStorage, "ClaimIssueSyncBinding", "CreateProject", "DisableIssueSyncBindingByID", "IssueSyncBindingByID", "IssueSyncStatusByBinding", "ListDueIssueSyncBindings", "RecordIssueSyncError", "RecordIssueSyncSuccess", "RefreshIssueSyncBinding", "UpsertIssueSyncBinding", "ImportBatch", "UpsertFederationBinding", "CreateExternalRootBinding", "RemoveProject", "CreateIssue", "UpsertImportMapping", "ImportMappingBySource", "PauseExternalRootBinding"),
	dbtest.Check("metadata and atomic edit", checkMetadataAndAtomicEdit, "CreateIssue", "CreateProject", "DesignateInboxProject", "EditIssueAtomic", "EventsAfter", "IssueByID", "LinkByEndpoints", "ListIssueContent", "PatchIssueMetadata", "PatchProjectMetadata", "ProjectByID"),
	dbtest.Check("import mappings", checkImportMappings, "AddLabel", "CreateComment", "CreateIssue", "CreateLink", "CreateProject", "ImportMappingBySource", "ImportMappingsByProjectSource", "UpsertImportMapping"),
	dbtest.CheckWithBackend("external root safety invariants", checkExternalRootSafetyInvariants, "ApplyExternalFieldProjection", "ApplyExternalRootProjection", "ClaimExternalRootBinding", "ClearPendingExternalComment", "CreateComment", "CreateLink", "CloseIssue", "ExternalRootBindingByID", "EnsureExternalRootLifecycleRequest", "HasLabel", "ImportMappingBySource", "IssueByID", "ListDueExternalRootBindings", "ListExternalFieldMappings", "PauseExternalRootBinding", "ReleaseExternalRootClaim", "RemoveLabelAndEvent", "RemoveProject", "ImportReplay", "ReopenIssue", "ResolveExternalFieldConflict", "RestoreProject", "ResumeExternalRootBinding", "SetPendingExternalComment", "UpsertExternalCommentProjection", "DeleteLinkByID", "SoftDeleteIssue", "UnbindExternalRootBinding", "UnmapExternalField", "UpsertExternalFieldMapping", "UpsertExternalFieldState", "UpsertFederationBinding", "UpsertImportMapping"),
	dbtest.CheckWithBackend("external root content ownership", checkExternalRootContentOwnership, "ApplyExternalRootProjection", "CreateExternalRootBinding", "CreateIssue", "CreateProject", "CreateProjectWithUID", "EditIssue", "EditIssueAtomic", "EnableProjectFederation", "ImportBatch", "ImportMappingBySource", "IngestFederationEvents", "IssueByID", "MaxEventID", "PauseExternalRootBinding", "UnbindExternalRootBinding", "UpsertImportMapping", "UpsertIssueSyncBinding"),
	dbtest.Check("github local activity", checkGitHubLocalActivity, "CreateProject", "ImportBatch", "ImportMappingBySource", "IssueByID", "CreateComment", "AddLabel", "CommentsByIssue", "LabelsByIssue", "EventsAfter", "ClaimOwner", "CloseIssue", "ReopenIssue", "EditIssueAtomic"),
}
