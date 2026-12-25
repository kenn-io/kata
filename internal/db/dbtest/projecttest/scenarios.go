// Package projecttest checks how a store creates, renames, merges and removes
// projects, who can reach them, and how issues move between them. Its tests run
// the checks against SQLite and PostgreSQL.
package projecttest

import (
	"testing"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

// Scenarios are the checks that every backend must pass.
var Scenarios = []dbtest.Scenario{
	dbtest.Check("comment graph project access", checkCommentGraphProjectAccess, "CreateProject", "CreateIssue", "CreateComment", "MoveIssueProject", "ReadCommentGraph"),
	dbtest.Check("move returns committed event", checkMoveReturnsCommittedEvent, "CreateIssue", "CreateProject", "EventsAfter", "MaxEventID", "MoveIssueProject"),
	dbtest.Check("eventless archived project purge advances snapshot cursor", checkEventlessArchivedProjectPurgeAdvancesSnapshotCursor, "ImportReplay", "ProjectByUID", "PurgeProject"),
	dbtest.Check("project purge retires hub binding", checkProjectPurgeRetiresHubBinding, "PurgeProject", "RemoveProject", "EnableProjectFederation", "ListFederationEnrollments"),
	dbtest.Check("project purge keeps spoke refusal", checkProjectPurgeKeepsSpokeRefusal, "PurgeProject", "AdoptProjectIntoFederation"),
	dbtest.Check("project purge issue event bounds", checkProjectPurgeIssueEventBounds, "PurgeProject", "RemoveProject", "ExportPurgeLog"),
	dbtest.Check("issue move old refs", checkMoveOldRefs, "MoveIssueProject"),
	dbtest.Check("issue move reused old refs", checkMoveReusedOldRefs, "CreateProject", "CreateIssue", "MoveIssueProject", "IssueByShortID", "IssueByUID", "SoftDeleteIssue", "RestoreIssue", "PurgeIssue"),
	dbtest.Check("issue move tree external claim", checkMoveTreeExternalClaim, "MoveIssueProject"),
	dbtest.Check("issue move tree expanded fence", checkMoveTreeExpandedFence, "MoveIssueProject"),
	dbtest.Check("issue move tree mapping collision", checkMoveTreeMappingCollision, "MoveIssueProject"),
	dbtest.Check("issue move merge reservations", checkMergeMoveReservations, "MoveIssueProject", "MergeProjects"),
	dbtest.Check("issue reset merge reservations", checkMergeResetReservations, "MoveIssueProject", "MergeProjects"),
	dbtest.Check("issue move tree", checkMoveTree, "MoveIssueProject"),
	dbtest.Check("issue move tree guards", checkMoveTreeGuards, "MoveIssueProject"),
	dbtest.Check("issue move tree stops at deleted issue", checkMoveTreeStopsAtDeletedIssue, "MoveIssueProject", "SoftDeleteIssue"),
	dbtest.Check("close rechecks evidence targets", checkCloseRechecksEvidenceTargets, "CloseIssueGuarded", "SoftDeleteIssue"),
	dbtest.Check("issue move tree archived descendant", checkMoveTreeArchivedDescendant, "MoveIssueProject", "RemoveProject"),
	dbtest.Check("project relocation", checkProjectRelocation, "AcquireClaim", "ClaimStatusReadOnly", "CountLiveClaims", "CountPendingClaims", "CreateIssue", "ClaimExternalRootBinding", "CreateExternalRootBinding", "CreateLink", "CreateProject", "CreateRecurrence", "EnqueuePendingClaim", "EventsAfter", "ExternalRootBindingByID", "ImportMappingBySource", "IssueByID", "LinkByEndpoints", "ListPendingClaimRequestsForIssue", "MaterializeNext", "MoveIssueProject", "RemoveProject", "UnbindExternalRootBinding", "MaxEventID", "ReleaseExternalRootClaim", "UpsertFederationBinding", "UpsertImportMapping", "UpsertIssueSyncBinding"),
	dbtest.Check("project merge", checkProjectMerge, "AttachAlias", "ClaimExternalRootBinding", "CreateExternalRootBinding", "CreateIssue", "CreateLink", "CreateProject", "CreateRecurrence", "EventsAfter", "ExternalRootBindingByID", "ImportMappingBySource", "IssueByID", "IssueByShortID", "LinksByIssue", "MergeProjects", "ProjectAliases", "ListRecurrencesByProject", "PatchProjectMetadata", "ProjectByID", "PurgeIssue", "ReleaseExternalRootClaim", "RemoveProject", "SetCronProjectPause", "SystemProject", "UpsertImportMapping", "UpsertIssueSyncBinding"),
	dbtest.Check("active projection exports", checkActiveProjectionExports, "AddLabel", "AttachAlias", "CreateComment", "CreateIssue", "CreateLink", "CreateProject", "CreateRecurrence", "ExportComments", "ExportEvents", "ExportImportMappings", "ExportIssueLabels", "ExportIssueSyncBindings", "ExportIssueSyncStatus", "ExportIssues", "ExportLinks", "ExportMeta", "ExportProjectAliases", "ExportProjects", "ExportRecurrences", "SoftDeleteIssue", "UpsertImportMapping", "UpsertIssueSyncBinding"),
	dbtest.Check("project access", func(t *testing.T, store db.Storage) error {
		RunProjectAccessMergeIsolation(t, store)
		RunProjectAccessConformance(t, store)
		RunProjectAccessTokenEnrollment(t, store)
		return nil
	}, "CreateTeam", "TeamByUID", "ListTeams", "DeleteTeam", "TeamMembers", "SetTeamMembership", "MigrateTeamActor", "ProjectAccessPolicy", "SetProjectAccessPolicy", "AccessibleProjectUIDs", "ProjectAccessibleToActor", "AnonymousAccessibleProjectUIDs", "AnonymousProjectAccess", "ProjectAccessRevision", "ProjectAccessTransactionFence", "ExportProjectAccess"),
}
