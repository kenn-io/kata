package feddb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/kata/internal/db"
)

// BaselineIssueClocks dates each issue snapshot of a hub's replay baseline at
// the newest change the snapshot holds. A spoke that installs the baseline sees
// no earlier hub event, so a snapshot must win over every edit older than its
// values and lose to every newer one. Dating it when it is written would undo
// edits a spoke made while it was offline.
//
// This differs from RelayCaptureIssueClock, which dates a checkpoint snapshot
// at the start of the history that the checkpoint replays over it.
//
// A clock is not one step later: a spoke whose own clock is behind gives its
// next edit exactly that step, and the edit could lose by origin. The snapshot
// carries the hub's origin, not that of the change. So when two spokes change
// one field at the same clock, the spoke that lost can keep showing its own
// value until the field changes again.
//
// Comments and claims set no value that a snapshot replaces, so they do not
// count. An author rewrite is a project event that changes issues, so it counts
// for all of them. An issue without any such event falls back to its last
// update, the time of its newest saved value.
func BaselineIssueClocks(ctx context.Context, tx federationHistoryQuery, projectID int64, issues []db.Issue) (map[string]db.EventHLCTimestamp, error) {
	var rewritten db.EventHLCTimestamp
	err := tx.QueryRowContext(ctx, `SELECT hlc_physical_ms, hlc_counter FROM events
 WHERE project_id=$1 AND type='project.author_rewritten'
 ORDER BY hlc_physical_ms DESC, hlc_counter DESC LIMIT 1`, projectID).Scan(&rewritten.PhysicalMS, &rewritten.Counter)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read latest author rewrite clock: %w", err)
	}
	clocks := make(map[string]db.EventHLCTimestamp, len(issues))
	for _, issue := range issues {
		clocks[issue.UID] = db.EventHLCTimestamp{PhysicalMS: issue.UpdatedAt.UnixMilli()}
	}
	// A moved issue keeps its earlier events in other projects, so events are
	// matched by issue alone.
	rows, err := tx.QueryContext(ctx, `SELECT issue_uid, hlc_physical_ms, hlc_counter FROM (
 SELECT e.issue_uid, e.hlc_physical_ms, e.hlc_counter,
        ROW_NUMBER() OVER (PARTITION BY e.issue_uid ORDER BY e.hlc_physical_ms DESC, e.hlc_counter DESC) AS newest
   FROM issues i JOIN events e ON e.issue_uid=i.uid
  WHERE i.project_id=$1 AND e.type<>'issue.commented' AND e.type NOT LIKE 'claim.%'
    AND NOT (e.type='issue.closed' AND e.hlc_physical_ms<$2)
) changes WHERE newest=1`, projectID, db.ImportedCloseClockLimit)
	if err != nil {
		return nil, fmt.Errorf("list baseline issue clocks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var issueUID string
		var clock db.EventHLCTimestamp
		if err := rows.Scan(&issueUID, &clock.PhysicalMS, &clock.Counter); err != nil {
			return nil, fmt.Errorf("scan baseline issue clock: %w", err)
		}
		clocks[issueUID] = clock
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list baseline issue clocks: %w", err)
	}
	if rewritten.PhysicalMS > 0 {
		for issueUID, clock := range clocks {
			if db.CompareEventHLC(rewritten, clock) > 0 {
				clocks[issueUID] = rewritten
			}
		}
	}
	return clocks, nil
}
