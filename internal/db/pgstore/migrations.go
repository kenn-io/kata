package pgstore

import (
	_ "embed"
	"fmt"
)

//go:embed schema.sql
var canonicalSchemaSQL string

//go:embed vector_schema.sql
var vectorSchemaSQL string

//go:embed migrations/000026_external_root_bridges.up.sql
var externalRootBridgesMigrationSQL string

//go:embed migrations/000027_comment_teammate.up.sql
var commentTeammateMigrationSQL string

//go:embed migrations/000028_issue_scoped_tokens.up.sql
var issueScopedTokensMigrationSQL string

//go:embed migrations/000029_expiring_assignments.up.sql
var expiringAssignmentsMigrationSQL string

//go:embed migrations/000030_issue_status_sync.up.sql
var issueStatusSyncMigrationSQL string

//go:embed migrations/000031_native_cron.up.sql
var nativeCronMigrationSQL string

//go:embed migrations/000032_comment_reply.up.sql
var commentReplyMigrationSQL string

//go:embed migrations/000033_project_hub_relay.up.sql
var projectHubRelayMigrationSQL string

//go:embed migrations/000034_comment_reply_index.up.sql
var commentReplyIndexMigrationSQL string

//go:embed migrations/000035_event_move_history_index.up.sql
var eventMoveHistoryIndexMigrationSQL string

//go:embed migrations/000038_event_reply_target_index.up.sql
var eventReplyTargetIndexMigrationSQL string

//go:embed migrations/000039_comment_uid_handle_index.up.sql
var commentUIDHandleIndexMigrationSQL string

//go:embed migrations/000041_comment_search.up.sql
var commentSearchMigrationSQL string

//go:embed migrations/000042_issue_created_order_index.up.sql
var issueCreatedOrderIndexMigrationSQL string

//go:embed migrations/000043_event_resolved_issue_index.up.sql
var eventResolvedIssueIndexMigrationSQL string

//go:embed migrations/000044_event_reset_from_index.up.sql
var eventResetFromIndexMigrationSQL string

//go:embed migrations/000045_issue_uid_prefix_index.up.sql
var issueUIDPrefixIndexMigrationSQL string

//go:embed migrations/000046_ready_priority_index.up.sql
var readyPriorityIndexMigrationSQL string

//go:embed migrations/000047_ready_updated_index.up.sql
var readyUpdatedIndexMigrationSQL string

//go:embed migrations/000048_event_moved_from_id_index.up.sql
var eventMovedFromIDIndexMigrationSQL string

//go:embed migrations/000049_cron_run_uid_index.up.sql
var cronRunUIDIndexMigrationSQL string

//go:embed migrations/000050_mcp_event_subscriptions.up.sql
var mcpEventSubscriptionsMigrationSQL string

//go:embed migrations/000051_event_issue_uid_id_index.up.sql
var eventIssueUIDIDIndexMigrationSQL string

//go:embed migrations/000052_kit_vector_catalog.up.sql
var kitVectorCatalogMigrationSQL string

//go:embed migrations/000053_event_project_moves_index.up.sql
var eventProjectMovesIndexMigrationSQL string

//go:embed migrations/000054_federation_cursor_fence.up.sql
var federationCursorFenceMigrationSQL string

//go:embed migrations/000055_federation_local_event_fence.up.sql
var federationLocalEventFenceMigrationSQL string

//go:embed migrations/000056_issue_metadata_index.up.sql
var issueMetadataIndexMigrationSQL string

//go:embed migrations/000057_claim_acceptance.up.sql
var claimAcceptanceMigrationSQL string

//go:embed migrations/000058_pending_claim_set_aside.up.sql
var pendingClaimSetAsideMigrationSQL string

//go:embed migrations/000059_cron_run_status_unchecked.up.sql
var cronRunStatusUncheckedMigrationSQL string

//go:embed migrations/000060_cron_summary_v2_indexes.up.sql
var cronSummaryV2IndexesMigrationSQL string

//go:embed migrations/000061_cron_access_tables.up.sql
var cronAccessTablesMigrationSQL string

//go:embed migrations/000062_close_idempotency_index.up.sql
var closeIdempotencyIndexMigrationSQL string

//go:embed migrations/000063_claim_violation_index.up.sql
var claimViolationIndexMigrationSQL string

//go:embed migrations/000064_api_token_access.up.sql
var apiTokenAccessMigrationSQL string

//go:embed migrations/000065_claim_issue_indexes.up.sql
var claimIssueIndexesMigrationSQL string

//go:embed migrations/000066_import_source_snapshot.up.sql
var importSourceSnapshotMigrationSQL string

//go:embed migrations/000067_import_owner_snapshot.up.sql
var importOwnerSnapshotMigrationSQL string

//go:embed migrations/000068_search_punctuation.up.sql
var searchPunctuationMigrationSQL string

//go:embed migrations/000069_close_message_search.up.sql
var closeMessageSearchMigrationSQL string

//go:embed migrations/000070_link_documents.up.sql
var linkDocumentsMigrationSQL string

//go:embed migrations/000071_issue_sync_binding_identity.up.sql
var issueSyncBindingIdentityMigrationSQL string

//go:embed migrations/000072_comment_vector_tables.up.sql
var commentVectorTablesMigrationSQL string

//go:embed migrations/000073_next_claim.up.sql
var nextClaimMigrationSQL string

//go:embed migrations/000074_search_fold.up.sql
var searchFoldMigrationSQL string

//go:embed migrations/000075_federation_quarantine_groups.up.sql
var federationQuarantineGroupsMigrationSQL string

//go:embed migrations/000076_event_issue_status_index.up.sql
var eventIssueStatusIndexMigrationSQL string

//go:embed migrations/000077_search_vector_size.up.sql
var searchVectorSizeMigrationSQL string

//go:embed migrations/000078_federation_link_refs.up.sql
var federationLinkRefsMigrationSQL string

//go:embed migrations/000079_federation_reset_import_mappings.up.sql
var federationResetImportMappingsMigrationSQL string

//go:embed migrations/000080_event_window_and_type_indexes.up.sql
var eventWindowAndTypeIndexesMigrationSQL string

// Migration is one immutable Postgres schema transition. Assets form an exact
// version chain; callers applying them externally must stamp ToVersion only
// after SQL succeeds in the same transaction.
type Migration struct {
	FromVersion int
	ToVersion   int
	Name        string
	SQL         string
}

// migrationAssets begins at the first schema version released with Postgres
// support. The first release installs canonicalSchemaSQL directly, so there
// is no historical Postgres database to upgrade in this branch.
var migrationAssets = []Migration{
	{
		FromVersion: 25,
		ToVersion:   26,
		Name:        "000026_external_root_bridges.up.sql",
		SQL:         externalRootBridgesMigrationSQL,
	},
	{
		FromVersion: 26,
		ToVersion:   27,
		Name:        "000027_comment_teammate.up.sql",
		SQL:         commentTeammateMigrationSQL,
	},
	{
		FromVersion: 27,
		ToVersion:   28,
		Name:        "000028_issue_scoped_tokens.up.sql",
		SQL:         issueScopedTokensMigrationSQL,
	},
	{
		FromVersion: 28,
		ToVersion:   29,
		Name:        "000029_expiring_assignments.up.sql",
		SQL:         expiringAssignmentsMigrationSQL,
	},
	{
		FromVersion: 29,
		ToVersion:   30,
		Name:        "000030_issue_status_sync.up.sql",
		SQL:         issueStatusSyncMigrationSQL,
	},
	{FromVersion: 30, ToVersion: 31, Name: "000031_native_cron.up.sql", SQL: nativeCronMigrationSQL},
	{FromVersion: 31, ToVersion: 32, Name: "000032_comment_reply.up.sql", SQL: commentReplyMigrationSQL},
	{FromVersion: 32, ToVersion: 33, Name: "000033_project_hub_relay.up.sql", SQL: projectHubRelayMigrationSQL},
	{FromVersion: 33, ToVersion: 34, Name: "000034_comment_reply_index.up.sql", SQL: commentReplyIndexMigrationSQL},
	{FromVersion: 34, ToVersion: 35, Name: "000035_event_move_history_index.up.sql", SQL: eventMoveHistoryIndexMigrationSQL},
	{FromVersion: 35, ToVersion: 38, Name: "000038_event_reply_target_index.up.sql", SQL: eventReplyTargetIndexMigrationSQL},
	{FromVersion: 38, ToVersion: 39, Name: "000039_comment_uid_handle_index.up.sql", SQL: commentUIDHandleIndexMigrationSQL},
	{FromVersion: 39, ToVersion: 41, Name: "000041_comment_search.up.sql", SQL: commentSearchMigrationSQL},
	{FromVersion: 41, ToVersion: 42, Name: "000042_issue_created_order_index.up.sql", SQL: issueCreatedOrderIndexMigrationSQL},
	{FromVersion: 42, ToVersion: 43, Name: "000043_event_resolved_issue_index.up.sql", SQL: eventResolvedIssueIndexMigrationSQL},
	{FromVersion: 43, ToVersion: 44, Name: "000044_event_reset_from_index.up.sql", SQL: eventResetFromIndexMigrationSQL},
	{FromVersion: 44, ToVersion: 45, Name: "000045_issue_uid_prefix_index.up.sql", SQL: issueUIDPrefixIndexMigrationSQL},
	{FromVersion: 45, ToVersion: 46, Name: "000046_ready_priority_index.up.sql", SQL: readyPriorityIndexMigrationSQL},
	{FromVersion: 46, ToVersion: 47, Name: "000047_ready_updated_index.up.sql", SQL: readyUpdatedIndexMigrationSQL},
	{FromVersion: 47, ToVersion: 48, Name: "000048_event_moved_from_id_index.up.sql", SQL: eventMovedFromIDIndexMigrationSQL},
	{FromVersion: 48, ToVersion: 49, Name: "000049_cron_run_uid_index.up.sql", SQL: cronRunUIDIndexMigrationSQL},
	{FromVersion: 49, ToVersion: 50, Name: "000050_mcp_event_subscriptions.up.sql", SQL: mcpEventSubscriptionsMigrationSQL},
	{FromVersion: 50, ToVersion: 51, Name: "000051_event_issue_uid_id_index.up.sql", SQL: eventIssueUIDIDIndexMigrationSQL},
	{FromVersion: 51, ToVersion: 52, Name: "000052_kit_vector_catalog.up.sql", SQL: kitVectorCatalogMigrationSQL},
	{FromVersion: 52, ToVersion: 53, Name: "000053_event_project_moves_index.up.sql", SQL: eventProjectMovesIndexMigrationSQL},
	{FromVersion: 53, ToVersion: 54, Name: "000054_federation_cursor_fence.up.sql", SQL: federationCursorFenceMigrationSQL},
	{FromVersion: 54, ToVersion: 55, Name: "000055_federation_local_event_fence.up.sql", SQL: federationLocalEventFenceMigrationSQL},
	{FromVersion: 55, ToVersion: 56, Name: "000056_issue_metadata_index.up.sql", SQL: issueMetadataIndexMigrationSQL},
	{FromVersion: 56, ToVersion: 57, Name: "000057_claim_acceptance.up.sql", SQL: claimAcceptanceMigrationSQL},
	{FromVersion: 57, ToVersion: 58, Name: "000058_pending_claim_set_aside.up.sql", SQL: pendingClaimSetAsideMigrationSQL},
	{FromVersion: 58, ToVersion: 59, Name: "000059_cron_run_status_unchecked.up.sql", SQL: cronRunStatusUncheckedMigrationSQL},
	{FromVersion: 59, ToVersion: 60, Name: "000060_cron_summary_v2_indexes.up.sql", SQL: cronSummaryV2IndexesMigrationSQL},
	{FromVersion: 60, ToVersion: 61, Name: "000061_cron_access_tables.up.sql", SQL: cronAccessTablesMigrationSQL},
	{FromVersion: 61, ToVersion: 62, Name: "000062_close_idempotency_index.up.sql", SQL: closeIdempotencyIndexMigrationSQL},
	{FromVersion: 62, ToVersion: 63, Name: "000063_claim_violation_index.up.sql", SQL: claimViolationIndexMigrationSQL},
	{FromVersion: 63, ToVersion: 64, Name: "000064_api_token_access.up.sql", SQL: apiTokenAccessMigrationSQL},
	{FromVersion: 64, ToVersion: 65, Name: "000065_claim_issue_indexes.up.sql", SQL: claimIssueIndexesMigrationSQL},
	{FromVersion: 65, ToVersion: 66, Name: "000066_import_source_snapshot.up.sql", SQL: importSourceSnapshotMigrationSQL},
	{FromVersion: 66, ToVersion: 67, Name: "000067_import_owner_snapshot.up.sql", SQL: importOwnerSnapshotMigrationSQL},
	{FromVersion: 67, ToVersion: 68, Name: "000068_search_punctuation.up.sql", SQL: searchPunctuationMigrationSQL},
	{FromVersion: 68, ToVersion: 69, Name: "000069_close_message_search.up.sql", SQL: closeMessageSearchMigrationSQL},
	{FromVersion: 69, ToVersion: 70, Name: "000070_link_documents.up.sql", SQL: linkDocumentsMigrationSQL},
	{FromVersion: 70, ToVersion: 71, Name: "000071_issue_sync_binding_identity.up.sql", SQL: issueSyncBindingIdentityMigrationSQL},
	{FromVersion: 71, ToVersion: 72, Name: "000072_comment_vector_tables.up.sql", SQL: commentVectorTablesMigrationSQL},
	{FromVersion: 72, ToVersion: 73, Name: "000073_next_claim.up.sql", SQL: nextClaimMigrationSQL},
	{FromVersion: 73, ToVersion: 74, Name: "000074_search_fold.up.sql", SQL: searchFoldMigrationSQL},
	{FromVersion: 74, ToVersion: 75, Name: "000075_federation_quarantine_groups.up.sql", SQL: federationQuarantineGroupsMigrationSQL},
	{FromVersion: 75, ToVersion: 76, Name: "000076_event_issue_status_index.up.sql", SQL: eventIssueStatusIndexMigrationSQL},
	{FromVersion: 76, ToVersion: 77, Name: "000077_search_vector_size.up.sql", SQL: searchVectorSizeMigrationSQL},
	{FromVersion: 77, ToVersion: 78, Name: "000078_federation_link_refs.up.sql", SQL: federationLinkRefsMigrationSQL},
	{FromVersion: 78, ToVersion: 79, Name: "000079_federation_reset_import_mappings.up.sql", SQL: federationResetImportMappingsMigrationSQL},
	{FromVersion: 79, ToVersion: 80, Name: "000080_event_window_and_type_indexes.up.sql", SQL: eventWindowAndTypeIndexesMigrationSQL},
}

// Migrations returns forward migrations from previously released Postgres
// schema versions. The returned slice is detached from the package registry.
func Migrations() []Migration {
	return append([]Migration(nil), migrationAssets...)
}

func migrationPath(fromVersion, toVersion int) ([]Migration, error) {
	if fromVersion == toVersion {
		return nil, nil
	}
	current := fromVersion
	path := make([]Migration, 0, len(migrationAssets))
	for current < toVersion {
		found := false
		for _, migration := range migrationAssets {
			if migration.FromVersion != current {
				continue
			}
			if migration.ToVersion > toVersion || migration.ToVersion <= current {
				return nil, fmt.Errorf("invalid postgres migration %s: %d to %d", migration.Name, migration.FromVersion, migration.ToVersion)
			}
			path = append(path, migration)
			current = migration.ToVersion
			found = true
			break
		}
		if !found {
			return nil, fmt.Errorf("no postgres migration path from schema_version %d to %d", current, toVersion)
		}
	}
	return path, nil
}
