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

// FederationPublicationPrefix keys a hub's record of one accepted publication.
const FederationPublicationPrefix = "federation.publication.v1/"

// FederationAdoptionPrefix keys a source project's pending relay adoption.
const FederationAdoptionPrefix = "federation.adoption.v1/"

// IsFederationLocalMetaKey identifies federation state tied to this instance.
func IsFederationLocalMetaKey(key string) bool {
	return strings.HasPrefix(key, FederationSpokeNamePrefix) ||
		strings.HasPrefix(key, FederationHeldCursorPrefix) ||
		strings.HasPrefix(key, FederationAcknowledgedEventPrefix) ||
		strings.HasPrefix(key, DisplacedRelayReceiptPrefix) ||
		strings.HasPrefix(key, FederationAcceptedCommentPrefix) ||
		strings.HasPrefix(key, FederationLeaveFencePrefix) ||
		strings.HasPrefix(key, FederationPublicationPrefix) ||
		strings.HasPrefix(key, FederationAdoptionPrefix)
}

// IsFederationRetainedProject reports whether the identity is a placeholder.
func IsFederationRetainedProject(ctx context.Context, queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, uid string) (bool, error) {
	var found bool
	err := queryer.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE key=$1)`, FederationRetainedProjectPrefix+uid).Scan(&found)
	return found, err
}

// ClearFederationRetainedProject retires placeholder ownership and the held cursor on deletion.
func ClearFederationRetainedProject(ctx context.Context, tx interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, uid string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, FederationHeldCursorPrefix+uid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE substr(key,1,length($1))=$1`, FederationAcceptedCommentPrefix+uid+"."); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, FederationRetainedProjectPrefix+uid)
	return err
}

// CheckFederationProjectIdentityRetirement protects only former identities
// still referenced by another joined project's portable issue history. Archive
// and leave retain the identity; purge and merge must wait for those streams to
// detach. Local history covered by an adoption baseline creates no dependency.
func CheckFederationProjectIdentityRetirement(ctx context.Context, tx federationHistoryQuery, project Project) error {
	joinedIDs, joinedUIDs := map[int64]bool{}, map[string]bool{}
	rows, err := tx.QueryContext(ctx, `SELECT p.id,p.uid FROM projects p
 JOIN federation_bindings b ON b.project_id=p.id WHERE p.id<>$1`, project.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var uid string
		if err := rows.Scan(&id, &uid); err != nil {
			_ = rows.Close()
			return err
		}
		joinedIDs[id], joinedUIDs[uid] = true, true
	}
	readErr, closeErr := rows.Err(), rows.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil {
		return closeErr
	}
	if len(joinedIDs) == 0 {
		return nil
	}
	for dependentUID := range joinedUIDs {
		key := FederationProjectIdentityDependencyPrefix + dependentUID + "." + project.UID
		var depends bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE key=$1)`, key).Scan(&depends); err != nil {
			return err
		}
		if depends {
			return ErrFederationProjectIdentityRequired
		}
	}
	cutoffs := map[string]int64{}
	if err := checkProjectEventsIdentityRetirement(ctx, tx, project, joinedIDs, joinedUIDs, cutoffs); err != nil {
		return err
	}
	return checkOtherProjectsMoveIdentityRetirement(ctx, tx, project, joinedIDs, joinedUIDs, cutoffs)
}

func checkProjectEventsIdentityRetirement(
	ctx context.Context,
	tx federationHistoryQuery,
	project Project,
	joinedIDs map[int64]bool,
	joinedUIDs map[string]bool,
	cutoffs map[string]int64,
) error {
	var afterID int64
	for {
		const limit = 1000
		rows, err := tx.QueryContext(ctx, `SELECT e.id,e.issue_uid,e.project_id,e.type,e.payload,i.project_id FROM events e
 JOIN issues i ON i.uid=e.issue_uid
 WHERE e.project_id=$1 AND e.type<>'sync.reset_required' AND e.id>$2
 ORDER BY e.id LIMIT $3`, project.ID, afterID, limit)
		if err != nil {
			return err
		}
		var count int
		var candidates []Event
		for rows.Next() {
			var event Event
			var issueUID, payload string
			var ownerID int64
			if err := rows.Scan(&event.ID, &issueUID, &event.ProjectID, &event.Type, &payload, &ownerID); err != nil {
				_ = rows.Close()
				return err
			}
			count++
			afterID = event.ID
			exposed := joinedIDs[ownerID]
			if !exposed && event.Type == "issue.moved" {
				parsed := PayloadMap([]byte(payload))
				from, _ := StringValue(parsed["from_project_uid"])
				exposed = parsed["snapshot"] != nil && joinedUIDs[from]
			}
			if !exposed {
				continue
			}
			event.IssueUID, event.Payload = new(issueUID), payload
			candidates = append(candidates, event)
		}
		readErr, closeErr := rows.Err(), rows.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		if len(candidates) > 0 {
			if err := loadFederationMoveHistoryCutoffs(ctx, tx, candidates, cutoffs); err != nil {
				return err
			}
			for _, event := range candidates {
				if event.ID >= cutoffs[*event.IssueUID] {
					return ErrFederationProjectIdentityRequired
				}
			}
		}
		if count < limit {
			return nil
		}
	}
}

func checkOtherProjectsMoveIdentityRetirement(
	ctx context.Context,
	tx federationHistoryQuery,
	project Project,
	joinedIDs map[int64]bool,
	joinedUIDs map[string]bool,
	cutoffs map[string]int64,
) error {
	projectRows, err := tx.QueryContext(ctx, `SELECT id FROM projects WHERE id<>$1 ORDER BY id`, project.ID)
	if err != nil {
		return err
	}
	var otherProjectIDs []int64
	for projectRows.Next() {
		var id int64
		if err := projectRows.Scan(&id); err != nil {
			_ = projectRows.Close()
			return err
		}
		otherProjectIDs = append(otherProjectIDs, id)
	}
	readErr, closeErr := projectRows.Err(), projectRows.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil {
		return closeErr
	}
	for _, otherProjectID := range otherProjectIDs {
		var afterID int64
		for {
			const limit = 1000
			rows, err := tx.QueryContext(ctx, `SELECT e.id,e.issue_uid,e.project_id,e.type,e.payload,i.project_id FROM events e
 JOIN issues i ON i.uid=e.issue_uid
 WHERE e.project_id=$1 AND e.type='issue.moved' AND e.id>$2
 ORDER BY e.id LIMIT $3`, otherProjectID, afterID, limit)
			if err != nil {
				return err
			}
			var count int
			var candidates []Event
			for rows.Next() {
				var event Event
				var issueUID, payload string
				var ownerID int64
				if err := rows.Scan(&event.ID, &issueUID, &event.ProjectID, &event.Type, &payload, &ownerID); err != nil {
					_ = rows.Close()
					return err
				}
				count++
				afterID = event.ID
				parsed := PayloadMap([]byte(payload))
				if parsed["snapshot"] == nil {
					continue // Bare local moves do not establish native federation lineage.
				}
				from, _ := StringValue(parsed["from_project_uid"])
				to, _ := StringValue(parsed["to_project_uid"])
				if from != project.UID && to != project.UID {
					continue
				}
				exposed := joinedIDs[ownerID] || joinedIDs[event.ProjectID] || joinedUIDs[from]
				if !exposed {
					continue
				}
				event.IssueUID, event.Payload = new(issueUID), payload
				candidates = append(candidates, event)
			}
			readErr, closeErr := rows.Err(), rows.Close()
			if readErr != nil {
				return readErr
			}
			if closeErr != nil {
				return closeErr
			}
			if len(candidates) > 0 {
				if err := loadFederationMoveHistoryCutoffs(ctx, tx, candidates, cutoffs); err != nil {
					return err
				}
				for _, event := range candidates {
					if event.ID >= cutoffs[*event.IssueUID] {
						return ErrFederationProjectIdentityRequired
					}
				}
			}
			if count < limit {
				break
			}
		}
	}
	return nil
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

// ClearFederationProjectIdentityDependencies retires the identity holds owned
// by a replica after its federation stream has been detached.
func ClearFederationProjectIdentityDependencies(ctx context.Context, tx *sql.Tx, dependentUID string) error {
	prefix := FederationProjectIdentityDependencyPrefix + dependentUID + "."
	_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE substr(key,1,length($1))=$1`, prefix)
	return err
}
