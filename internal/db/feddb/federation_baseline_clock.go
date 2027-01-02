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
// The snapshot carries the hub's origin, which decides between equal clocks. If
// the newest change came from a higher origin, the hub would still apply that
// origin and a spoke the snapshot's, and they could pick different values. Such
// a snapshot is dated one step later, so it decides on both sides. Others are
// not: a spoke whose own clock is behind gives its next edit exactly that step,
// and the edit could lose by origin.
//
// Only changes that federation delivers count. Records such as claims, refused
// closes and reached schedules change nothing. Comments, edits of comments and
// connector records are delivered, but set no value that a snapshot replaces, so
// they do not count either. An author rewrite is a project event that changes
// issues, so it counts for all of them. An issue without any such event falls
// back to its last update, the time of its newest saved value.
func BaselineIssueClocks(ctx context.Context, tx federationHistoryQuery, projectID int64, hubUID string, issues []db.Issue) (map[string]db.EventHLCTimestamp, error) {
	var rewritten db.FoldClock
	err := tx.QueryRowContext(ctx, `SELECT hlc_physical_ms, hlc_counter, origin_instance_uid FROM events
 WHERE project_id=$1 AND type='project.author_rewritten'
 ORDER BY hlc_physical_ms DESC, hlc_counter DESC LIMIT 1`, projectID).Scan(&rewritten.HLCPhysicalMS, &rewritten.HLCCounter, &rewritten.OriginInstanceUID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read latest author rewrite clock: %w", err)
	}
	newest := make(map[string]db.FoldClock, len(issues))
	for _, issue := range issues {
		newest[issue.UID] = db.FoldClock{HLCPhysicalMS: issue.UpdatedAt.UnixMilli()}
	}
	// A moved issue keeps its earlier events in other projects, so events are
	// matched by issue alone.
	//nolint:gosec // G202: only fixed event types are concatenated; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT issue_uid, hlc_physical_ms, hlc_counter, origin_instance_uid FROM (
 SELECT e.issue_uid, e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid,
        RANK() OVER (PARTITION BY e.issue_uid ORDER BY e.hlc_physical_ms DESC, e.hlc_counter DESC) AS position
   FROM issues i JOIN events e ON e.issue_uid=i.uid
  WHERE i.project_id=$1 AND e.type IN (`+db.FederationPushEventTypesSQL()+`)
    AND e.type NOT IN ('issue.commented','issue.comment_edited','issue.close_history') AND e.type NOT LIKE 'issue.external!_%' ESCAPE '!'
    AND NOT (e.type='issue.closed' AND e.hlc_physical_ms<$2)
) changes WHERE position=1`, projectID, db.ImportedCloseClockLimit)
	if err != nil {
		return nil, fmt.Errorf("list baseline issue clocks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	dated := make(map[string]bool, len(issues))
	for rows.Next() {
		var issueUID string
		var clock db.FoldClock
		if err := rows.Scan(&issueUID, &clock.HLCPhysicalMS, &clock.HLCCounter, &clock.OriginInstanceUID); err != nil {
			return nil, fmt.Errorf("scan baseline issue clock: %w", err)
		}
		if !dated[issueUID] || db.CompareClock(clock, newest[issueUID]) > 0 {
			newest[issueUID] = clock
		}
		dated[issueUID] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list baseline issue clocks: %w", err)
	}
	clocks := make(map[string]db.EventHLCTimestamp, len(newest))
	for issueUID, clock := range newest {
		if db.CompareClock(rewritten, clock) > 0 {
			clock = rewritten
		}
		if clock.OriginInstanceUID > hubUID {
			clock.HLCCounter++
		}
		clocks[issueUID] = db.EventHLCTimestamp{PhysicalMS: clock.HLCPhysicalMS, Counter: clock.HLCCounter}
	}
	return clocks, nil
}
