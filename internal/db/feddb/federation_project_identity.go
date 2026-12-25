package feddb

import (
	"context"
	"database/sql"

	"go.kenn.io/kata/internal/db"
)

// IsFederationRetainedProject reports whether the identity is a placeholder.
func IsFederationRetainedProject(ctx context.Context, queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, uid string) (bool, error) {
	var found bool
	err := queryer.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE key=$1)`, db.FederationRetainedProjectPrefix+uid).Scan(&found)
	return found, err
}

// ClearFederationRetainedProject retires placeholder ownership and the held cursor on deletion.
func ClearFederationRetainedProject(ctx context.Context, tx interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, uid string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, db.FederationHeldCursorPrefix+uid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE substr(key,1,length($1))=$1`, db.FederationAcceptedCommentPrefix+uid+"."); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, db.FederationRetainedProjectPrefix+uid)
	return err
}

// CheckFederationProjectIdentityRetirement protects only former identities
// still referenced by another joined project's portable issue history. Archive
// and leave retain the identity; purge and merge must wait for those streams to
// detach. Local history covered by an adoption baseline creates no dependency.
func CheckFederationProjectIdentityRetirement(ctx context.Context, tx federationHistoryQuery, project db.Project) error {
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
		key := db.FederationProjectIdentityDependencyPrefix + dependentUID + "." + project.UID
		var depends bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE key=$1)`, key).Scan(&depends); err != nil {
			return err
		}
		if depends {
			return db.ErrFederationProjectIdentityRequired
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
	project db.Project,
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
		var candidates []db.Event
		for rows.Next() {
			var event db.Event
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
				parsed := db.PayloadMap([]byte(payload))
				from, _ := db.StringValue(parsed["from_project_uid"])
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
					return db.ErrFederationProjectIdentityRequired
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
	project db.Project,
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
			var candidates []db.Event
			for rows.Next() {
				var event db.Event
				var issueUID, payload string
				var ownerID int64
				if err := rows.Scan(&event.ID, &issueUID, &event.ProjectID, &event.Type, &payload, &ownerID); err != nil {
					_ = rows.Close()
					return err
				}
				count++
				afterID = event.ID
				parsed := db.PayloadMap([]byte(payload))
				if parsed["snapshot"] == nil {
					continue // Bare local moves do not establish native federation lineage.
				}
				from, _ := db.StringValue(parsed["from_project_uid"])
				to, _ := db.StringValue(parsed["to_project_uid"])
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
						return db.ErrFederationProjectIdentityRequired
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

// ClearFederationProjectIdentityDependencies retires the identity holds owned
// by a replica after its federation stream has been detached.
func ClearFederationProjectIdentityDependencies(ctx context.Context, tx *sql.Tx, dependentUID string) error {
	prefix := db.FederationProjectIdentityDependencyPrefix + dependentUID + "."
	_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE substr(key,1,length($1))=$1`, prefix)
	return err
}
