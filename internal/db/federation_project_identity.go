package db

import (
	"context"
	"database/sql"
	"strings"
)

// FederationProjectIdentityDependencyPrefix stores former project UIDs that a
// joined replica still needs after a reset removes its move events.
const FederationProjectIdentityDependencyPrefix = "federation_identity_dependency."

// FederationRetainedProjectPrefix marks identities created for absent projects
// until they are both restored and bound to their hub.
const FederationRetainedProjectPrefix = "federation_retained_project."

// FederationLeaveFencePrefix records a prepared replica leave.
const FederationLeaveFencePrefix = "federation_leave_fence."

// IsFederationLocalMetaKey identifies federation state tied to this instance.
func IsFederationLocalMetaKey(key string) bool {
	return strings.HasPrefix(key, FederationSpokeNamePrefix) ||
		strings.HasPrefix(key, FederationHeldCursorPrefix) ||
		strings.HasPrefix(key, FederationAcknowledgedEventPrefix) ||
		strings.HasPrefix(key, DisplacedRelayReceiptPrefix) ||
		strings.HasPrefix(key, FederationAcceptedCommentPrefix) ||
		strings.HasPrefix(key, FederationLeaveFencePrefix) ||
		strings.HasPrefix(key, PrivateIssuePrefix) ||
		strings.HasPrefix(key, FederationRecurrenceMetadataPrefix) ||
		strings.HasPrefix(key, FederationImportMappingMetadataPrefix) ||
		strings.HasPrefix(key, FederationImportMappingPendingPrefix) ||
		strings.HasPrefix(key, FederationImportMappingMovePrefix) ||
		strings.HasPrefix(key, FederationImportMappingMovePendingPrefix) ||
		strings.HasPrefix(key, FederationImportMappingMoveAnyPrefix) ||
		strings.HasPrefix(key, CronPrunedEventMetadataPrefix)
}

// PreserveFederationProjectIdentityDependencies records native move endpoints
// before a reset deletes their events. The dependency belongs to the joined
// project stream and is retired when that stream leaves federation.
func PreserveFederationProjectIdentityDependencies(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var dependentUID string
	var role sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT p.uid,b.role FROM projects p
 LEFT JOIN federation_bindings b ON b.project_id=p.id WHERE p.id=$1`, projectID).Scan(&dependentUID, &role); err != nil {
		return err
	}
	if !role.Valid || role.String != string(FederationRoleSpoke) {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT e.payload FROM events e
 WHERE e.type='issue.moved' AND e.issue_uid IN (SELECT uid FROM issues WHERE project_id=$1)`, projectID)
	if err != nil {
		return err
	}
	dependencies := map[string]struct{}{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			_ = rows.Close()
			return err
		}
		payload := PayloadMap([]byte(raw))
		snapshot, hasSnapshot := payload["snapshot"]
		if !hasSnapshot || strings.TrimSpace(string(snapshot)) == "null" {
			continue // A local snapshotless move has no portable federation lineage.
		}
		for _, key := range []string{"from_project_uid", "to_project_uid"} {
			projectUID, _ := StringValue(payload[key])
			if projectUID != "" && projectUID != dependentUID {
				dependencies[projectUID] = struct{}{}
			}
		}
	}
	readErr, closeErr := rows.Err(), rows.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil {
		return closeErr
	}
	for requiredUID := range dependencies {
		key := FederationProjectIdentityDependencyPrefix + dependentUID + "." + requiredUID
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,'1') ON CONFLICT(key) DO NOTHING`, key); err != nil {
			return err
		}
	}
	return nil
}
