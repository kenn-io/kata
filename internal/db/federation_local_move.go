package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/kata/internal/httpurl"
)

// MoveRowsQuery reads one or more rows. Transactions and stores provide it.
type MoveRowsQuery interface {
	MoveQuery
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// LocallyMovedIssue is an issue that left a project for another local project
// while neither was federated. No hub knows about the move.
type LocallyMovedIssue struct {
	UID         string
	ShortID     string
	Title       string
	ProjectName string
	projectUID  string
}

// federationMovedAwayMark is the acknowledgement value for events that stay
// unpublished because their issue moved away locally. Unlike "1" it does not
// claim that the hub has them, and unlike "local" it does not block moves.
const federationMovedAwayMark = "moved"

// federationUnacceptedLocalSQL identifies local events kept off the hub,
// whether refused on rejoin ("local") or withheld for a locally moved issue.
func federationUnacceptedLocalSQL(alias string) string {
	return `EXISTS (SELECT 1 FROM meta WHERE key='` + FederationAcknowledgedEventPrefix + `' || (SELECT uid FROM projects WHERE id=` + alias + `.project_id) || '.' || ` + alias + `.uid AND value IN ('local','` + federationMovedAwayMark + `'))`
}

// isLocalMove reports whether a move was made outside federation. Moves from a
// federated project always carry the issue snapshot that hubs require.
func isLocalMove(payload string) bool {
	snapshot, ok := PayloadMap(jsontext.Value(payload))["snapshot"]
	return !ok || strings.TrimSpace(string(snapshot)) == "null"
}

// localMoveHoldsProject reports whether holderID holds issueUID because of a
// local (snapshotless) move that no later local relocation has relinquished.
// Unapplied hub moves carry snapshots and originate elsewhere, so inserting
// them during reconnect or rejoin cannot drop local protection.
func localMoveHoldsProject(ctx context.Context, q MoveRowsQuery, issueUID string, holderID int64) (bool, FoldClock, error) {
	var localOrigin string
	if err := q.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='instance_uid'`).Scan(&localOrigin); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, FoldClock{}, err
	}
	rows, err := q.QueryContext(ctx, `SELECT id,project_id,origin_instance_uid,uid,payload,hlc_physical_ms,hlc_counter
 FROM events WHERE issue_uid=$1 AND type='issue.moved' ORDER BY id DESC`, issueUID)
	if err != nil {
		return false, FoldClock{}, err
	}
	defer func() { _ = rows.Close() }()
	var (
		hasLatest    bool
		latestID     int64
		latestProjID int64
		latestLocal  bool
		latestClock  FoldClock
	)
	for rows.Next() {
		var (
			id, projID    int64
			origin, uid   string
			payload       string
			hlcMS, hlcCnt int64
		)
		if err := rows.Scan(&id, &projID, &origin, &uid, &payload, &hlcMS, &hlcCnt); err != nil {
			return false, FoldClock{}, err
		}
		localMove := isLocalMove(payload)
		if !localMove && (localOrigin == "" || origin != localOrigin) {
			continue
		}
		clock := FoldClock{HLCPhysicalMS: hlcMS, HLCCounter: hlcCnt, OriginInstanceUID: origin, EventUID: uid}
		if !hasLatest || CompareClock(clock, latestClock) > 0 || (CompareClock(clock, latestClock) == 0 && id > latestID) {
			hasLatest = true
			latestID = id
			latestProjID = projID
			latestLocal = localMove
			latestClock = clock
		}
	}
	if err := rows.Err(); err != nil {
		return false, FoldClock{}, err
	}
	if !hasLatest || !latestLocal || latestProjID != holderID {
		return false, FoldClock{}, nil
	}
	return true, latestClock, nil
}

// federationMoveClaimProject returns the project whose hub stream claims an
// unjoined move target, so same-hub moves still park normally while moves
// from another hub cannot displace a locally held issue.
func federationMoveClaimProject(ctx context.Context, tx MoveQuery, move FoldEvent, sourceID, projectID int64) (int64, error) {
	fromUID, _ := StringValue(PayloadMap(move.Payload)["from_project_uid"])
	if fromUID == "" {
		return 0, nil
	}
	var fromID int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE uid=$1`, fromUID).Scan(&fromID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if fromID == sourceID {
		return projectID, nil
	}
	return fromID, nil
}

// federationLocalMoveHolds reports whether holderID keeps an issue that
// projectID's hub stream claims. A local move put the issue there, so the hub's
// copy must not take it back. Two direct spokes of one hub exchange moves
// through that hub instead.
func federationLocalMoveHoldClock(ctx context.Context, tx MoveRowsQuery, issueUID string, holderID, projectID int64) (bool, FoldClock, error) {
	holds, clock, err := localMoveHoldsProject(ctx, tx, issueUID, holderID)
	if err != nil || !holds {
		return false, FoldClock{}, err
	}
	shared, err := sameNativeHub(ctx, tx, holderID, projectID)
	if err != nil || shared {
		return false, FoldClock{}, err
	}
	return true, clock, nil
}

func federationLocalMoveHolds(ctx context.Context, tx MoveRowsQuery, issueUID string, holderID, projectID int64) (bool, error) {
	held, _, err := federationLocalMoveHoldClock(ctx, tx, issueUID, holderID, projectID)
	return held, err
}

func sameNativeHub(ctx context.Context, tx MoveQuery, a, b int64) (bool, error) {
	first, err := federationNativeHubOrigin(ctx, tx, a)
	if err != nil || first == "" {
		return false, err
	}
	second, err := federationNativeHubOrigin(ctx, tx, b)
	return first == second, err
}

func federationNativeHubProjectUIDs(ctx context.Context, tx MoveRowsQuery, projectID int64) (string, error) {
	origin, err := federationNativeHubOrigin(ctx, tx, projectID)
	if err != nil || origin == "" {
		return "", err
	}
	rows, err := tx.QueryContext(ctx, `SELECT p.uid,b.hub_url FROM projects p
 JOIN federation_bindings b ON b.project_id=p.id
 WHERE b.role='spoke' AND b.relay_config IS NULL`)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	var uids []string
	for rows.Next() {
		var uid, hubURL string
		if err := rows.Scan(&uid, &hubURL); err != nil {
			return "", err
		}
		if peerOrigin, err := httpurl.CanonicalHTTPOrigin(hubURL); err == nil && peerOrigin == origin {
			uids = append(uids, uid)
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(uids) == 0 {
		return "", nil
	}
	slices.Sort(uids)
	return "," + strings.Join(uids, ",") + ",", nil
}

// ListLocallyMovedIssues lists the issues that a sync of projectID leaves in
// the local project that holds them now, limited to projects the caller may see.
func ListLocallyMovedIssues(ctx context.Context, tx *sql.Tx, projectID int64) ([]LocallyMovedIssue, error) {
	held, err := locallyMovedIssues(ctx, tx, projectID)
	if err != nil {
		return nil, err
	}
	var issues []LocallyMovedIssue
	for _, item := range held {
		if !item.deleted && ProjectAttributionVisible(ctx, item.projectUID) {
			issues = append(issues, item.LocallyMovedIssue)
		}
	}
	return issues, nil
}

type heldIssue struct {
	LocallyMovedIssue
	holderID int64
	deleted  bool
}

func locallyMovedIssues(ctx context.Context, tx *sql.Tx, projectID int64) ([]heldIssue, error) {
	rows, err := tx.QueryContext(ctx, `SELECT i.uid,i.short_id,i.title,i.deleted_at IS NOT NULL,p.id,p.uid,p.name
 FROM (SELECT DISTINCT issue_uid,project_id FROM events WHERE type='issue.moved' AND project_id<>$1) m
 JOIN issues i ON i.uid=m.issue_uid AND i.project_id=m.project_id
 JOIN projects p ON p.id=i.project_id
 WHERE EXISTS(SELECT 1 FROM events h WHERE h.issue_uid=i.uid AND h.project_id=$1)
 ORDER BY p.name,i.id`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list locally moved issues: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var items []heldIssue
	for rows.Next() {
		var item heldIssue
		if err := rows.Scan(&item.UID, &item.ShortID, &item.Title, &item.deleted, &item.holderID, &item.projectUID, &item.ProjectName); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	shared := map[int64]bool{}
	var kept []heldIssue
	for _, item := range items {
		if _, known := shared[item.holderID]; !known {
			if shared[item.holderID], err = sameNativeHub(ctx, tx, item.holderID, projectID); err != nil {
				return nil, err
			}
		}
		if shared[item.holderID] {
			continue
		}
		holds, _, err := localMoveHoldsProject(ctx, tx, item.UID, item.holderID)
		if err != nil {
			return nil, err
		}
		if holds {
			kept = append(kept, item)
		}
	}
	return kept, nil
}

// WithholdLocallyMovedIssueEvents keeps a rejoining project from publishing
// edits it made to an issue before the issue moved to another local project.
// It runs when the binding is created: a joined project cannot exchange issues
// with a local one, so the set holds until the project leaves. If an issue
// returned to projectID after unrelated pushes advanced the cursor past its
// withheld events, it preserves explicit acknowledgements for that accepted
// work and rewinds the cursor so the returned issue's history replays.
func WithholdLocallyMovedIssueEvents(ctx context.Context, tx *sql.Tx, projectID int64, origin string) error {
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		return err
	}
	var pushCursor int64
	if err := tx.QueryRowContext(ctx, `SELECT push_cursor_event_id FROM federation_bindings WHERE project_id=$1`, projectID).Scan(&pushCursor); err != nil {
		return err
	}
	var heldCursor sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT CAST(value AS BIGINT) FROM meta WHERE key=$1`, FederationHeldCursorPrefix+projectUID).Scan(&heldCursor); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	effectiveCursor := pushCursor
	if heldCursor.Valid && heldCursor.Int64 > effectiveCursor {
		effectiveCursor = heldCursor.Int64
	}

	prefix := FederationAcknowledgedEventPrefix + projectUID + "."
	var minReturned sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MIN(e.id) FROM events e
 JOIN meta m ON m.key=$1 || e.uid AND m.value=$2
 JOIN issues i ON i.uid=e.issue_uid AND i.project_id=$3
 WHERE e.project_id=$3 AND e.origin_instance_uid=$4`,
		prefix, federationMovedAwayMark, projectID, origin).Scan(&minReturned); err != nil {
		return fmt.Errorf("find returned withheld events: %w", err)
	}
	if minReturned.Valid && minReturned.Int64 <= effectiveCursor {
		// Record explicit acknowledgements for unrelated events accepted in
		// [minReturned, effectiveCursor] before rewinding. Existing markers
		// ('1', 'local', or 'moved' on still-away issues) are preserved.
		//nolint:gosec // G202: only the fixed event type list is concatenated; values are bound.
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value)
 SELECT $1 || e.uid,'1' FROM events e
 WHERE e.project_id=$2 AND e.origin_instance_uid=$3
 AND e.id>=$4 AND e.id<=$5
 AND e.type IN (`+FederationPushEventTypesSQL()+`)
 ON CONFLICT(key) DO NOTHING`,
			prefix, projectID, origin, minReturned.Int64, effectiveCursor); err != nil {
			return fmt.Errorf("preserve acknowledged events before rewind: %w", err)
		}
		rewound := minReturned.Int64 - 1
		if pushCursor >= minReturned.Int64 {
			if _, err := tx.ExecContext(ctx, `UPDATE federation_bindings SET push_cursor_event_id=$1 WHERE project_id=$2 AND push_cursor_event_id>$1`,
				rewound, projectID); err != nil {
				return fmt.Errorf("rewind push cursor for returned issue: %w", err)
			}
		}
		if heldCursor.Valid && heldCursor.Int64 >= minReturned.Int64 {
			if _, err := tx.ExecContext(ctx, `UPDATE meta SET value=$1 WHERE key=$2`,
				strconv.FormatInt(rewound, 10), FederationHeldCursorPrefix+projectUID); err != nil {
				return fmt.Errorf("rewind held cursor for returned issue: %w", err)
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM meta
 WHERE key>=$1 AND key<$2 AND substr(key,1,length($1))=$1 AND value=$3
 AND EXISTS (SELECT 1 FROM events e JOIN issues i ON i.uid=e.issue_uid AND i.project_id=$4
  WHERE e.project_id=$4 AND e.uid=substr(meta.key,length($1)+1))`,
		prefix, prefix+"z", federationMovedAwayMark, projectID); err != nil {
		return fmt.Errorf("clear returned withheld events: %w", err)
	}

	held, err := locallyMovedIssues(ctx, tx, projectID)
	if err != nil {
		return err
	}
	for _, item := range held {
		//nolint:gosec // G202: only the fixed event type list is concatenated; values are bound.
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) SELECT $1 || e.uid,$2 FROM events e
 WHERE e.issue_uid=$3 AND e.project_id=$4 AND e.origin_instance_uid=$5 AND e.id>$6
 AND e.type IN (`+FederationPushEventTypesSQL()+`) ON CONFLICT(key) DO NOTHING`,
			prefix, federationMovedAwayMark, item.UID, projectID, origin, effectiveCursor); err != nil {
			return fmt.Errorf("withhold events of moved issue: %w", err)
		}
	}
	return nil
}

// ReplicaIssueHeldLocally reports whether an issue belongs to the hub stream of
// the replica streamUID and only a local move took it out of that project. The
// stream then carries the hub's copy, not the one this instance keeps.
func ReplicaIssueHeldLocally(ctx context.Context, q MoveRowsQuery, issueUID, streamUID string) (bool, error) {
	var holderID, streamID int64
	err := q.QueryRowContext(ctx, `SELECT i.project_id,p.id FROM projects p
 JOIN federation_bindings b ON b.project_id=p.id AND b.role='spoke'
 JOIN issues i ON i.uid=$1 AND i.project_id<>p.id
 WHERE p.uid=$2`, issueUID, streamUID).Scan(&holderID, &streamID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return federationLocalMoveHolds(ctx, q, issueUID, holderID, streamID)
}
