package db

import (
	"context"
	"database/sql"
	"fmt"
	"math"
)

func federationPollExcludedSQL(includeBaselineCloses bool) string {
	if !includeBaselineCloses {
		return `e.type NOT IN ('sync.reset_required','` + ProjectInboxUpdatedEventType + `','issue.close_history')`
	}
	return `e.type NOT IN ('sync.reset_required','` + ProjectInboxUpdatedEventType + `')`
}

func federationCandidates(postgres, includeBaselineCloses bool) (string, string) {
	excluded := federationPollExcludedSQL(includeBaselineCloses)
	if postgres {
		movedFrom := `e.payload::jsonb->>'from_project_uid'`
		// Keep each leading index key out of an equality equivalence class so
		// PostgreSQL cannot drop it from ORDER BY <key>, e.id LIMIT 1 and fall
		// back to walking events_pkey through unrelated history after ANALYZE
		// or under a cached generic plan.
		candidates := `SELECT (SELECT e.id FROM events e WHERE (e.project_id, e.id)>($1, $2) AND e.project_id<=$1 AND ` + excluded + ` ORDER BY e.project_id, e.id LIMIT 1) AS id
 UNION ALL SELECT (SELECT e.id FROM events e WHERE e.type='issue.moved' AND (` + movedFrom + `, e.id)>($3, $2) AND ` + movedFrom + `<=$3 ORDER BY ` + movedFrom + `, e.id LIMIT 1)
 UNION ALL SELECT (SELECT e.id FROM events e WHERE e.issue_uid IS NOT NULL AND (e.issue_uid, e.id)>(subject.uid, $2) AND e.issue_uid<=subject.uid AND ` + excluded + ` ORDER BY e.issue_uid, e.id LIMIT 1)
 FROM issues subject WHERE subject.project_id=$1`
		return movedFrom, candidates
	}
	movedFrom := `json_extract(e.payload,'$.from_project_uid')`
	// ANALYZE can otherwise favor an ID walk through unrelated history.
	candidates := `SELECT (SELECT e.id FROM events e INDEXED BY idx_events_project WHERE e.project_id=$1 AND e.id>$2 AND ` + excluded + ` ORDER BY e.id LIMIT 1) AS id
 UNION ALL SELECT (SELECT e.id FROM events e INDEXED BY idx_events_moved_from_id WHERE e.type='issue.moved' AND ` + movedFrom + `=$3 AND e.id>$2 ORDER BY e.id LIMIT 1)
 UNION ALL SELECT (SELECT e.id FROM events e INDEXED BY idx_events_issue_uid_id WHERE e.issue_uid=+subject.uid AND e.id>$2 AND ` + excluded + ` ORDER BY e.id LIMIT 1)
 FROM issues subject WHERE subject.project_id=$1`
	return movedFrom, candidates
}

// ReadFederationEventPage skips unrelated gaps within the caller's snapshot.
// query appends a suffix to the backend event projection and decodes its rows.
// ReadFederationTransaction validates issue ownership before reading pages.
func ReadFederationEventPage(ctx context.Context, tx *sql.Tx, project Project, issueUID string, afterID int64, limit int, postgres bool, query func(string, ...any) ([]Event, error)) ([]Event, error) {
	return ReadFederationEventPageWithOptions(ctx, tx, project, issueUID, afterID, limit, postgres, true, query)
}

// ReadFederationEventPageWithOptions is ReadFederationEventPage with optional
// filtering of hub-baseline issue.close_history events for older spokes.
func ReadFederationEventPageWithOptions(ctx context.Context, tx *sql.Tx, project Project, issueUID string, afterID int64, limit int, postgres, includeBaselineCloses bool, query func(string, ...any) ([]Event, error)) ([]Event, error) {
	excluded := federationPollExcludedSQL(includeBaselineCloses)
	if issueUID != "" {
		return query(` WHERE e.issue_uid=$1 AND `+excluded+` AND e.id>$2 ORDER BY e.id LIMIT $3`, issueUID, afterID, limit)
	}
	movedFrom, candidates := federationCandidates(postgres, includeBaselineCloses)
	var maxID int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM events`).Scan(&maxID); err != nil {
		return nil, fmt.Errorf("federation event presence: %w", err)
	}
	if maxID <= afterID {
		return []Event{}, nil
	}
	// The count only sizes the page windows, so it stops one past the gap:
	// any larger count picks the same windows. Spokes move their cursor past
	// every empty poll, so the gap is what the hub wrote since the last one.
	var issueCount int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM issues WHERE project_id=$1 LIMIT $2) owned`, project.ID, maxID-afterID+1).Scan(&issueCount); err != nil {
		return nil, fmt.Errorf("federation issue count: %w", err)
	}
	width := max(int64(limit), issueCount)
	// Both forms select the same events. Looking up each event's issue costs
	// one index probe per event; reading the owned issues costs one row per
	// issue. Use whichever reads less for this window.
	ownedByEvent := `(SELECT i.project_id FROM issues i WHERE i.uid=e.issue_uid)=$1`
	ownedByIssue := `e.issue_uid IN (SELECT uid FROM issues WHERE project_id=$1)`
	next := ` WHERE e.id=(SELECT MIN(id) FROM (` + candidates + `) candidates)`
	events := []Event{}
	// Nothing in this snapshot is newer than maxID.
	for pos, span := afterID, width; len(events) < limit && pos < maxID; {
		end := pos + min(span, math.MaxInt64-pos)
		owned := ownedByIssue
		if min(end, maxID)-pos < issueCount {
			owned = ownedByEvent
		}
		visible := `(e.project_id=$1 OR ` + owned + `
 OR (e.type='issue.moved' AND ` + movedFrom + `=(SELECT uid FROM projects WHERE id=$1))) AND ` + excluded
		page, err := query(` WHERE `+visible+` AND e.id>$2 AND e.id<=$3 ORDER BY e.id LIMIT $4`, project.ID, pos, end, limit-len(events))
		if err != nil {
			return nil, err
		}
		// Widen after each productive window and reset after each seek.
		events, pos, span = append(events, page...), end, span+min(span, math.MaxInt64-span)
		if len(page) == 0 && pos < maxID {
			candidate, err := query(next, project.ID, pos, project.UID)
			if err != nil {
				return nil, err
			}
			if len(candidate) == 0 {
				break
			}
			pos, span = candidate[0].ID-1, width
		}
	}
	return events, nil
}
