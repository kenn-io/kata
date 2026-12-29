package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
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

// federationLocalMoveMark retires a local (snapshotless) issue.moved event in
// a rejoining project so returning an issue from a private project does not
// queue a move that requires nonexistent source credentials.
const federationLocalMoveMark = "local_move"

// FederationLocalMovePrefix stores durable local-move hold records keyed by
// immutable issue UID so protection survives --adopt-existing event deletion
// and project UID replacement. The exclusive upper bound increments the final
// letter so range scans agree across binary and locale-based collations.
const (
	FederationLocalMovePrefix       = "federation_local_move."
	federationLocalMovePrefixEnd    = "federation_local_movf"
	federationAcknowledgedPrefixEnd = "federation_acknowledged_evenu"
)

type preservedLocalMove struct {
	HolderProjectUID string    `json:"holder_project_uid"`
	Clock            FoldClock `json:"clock"`
}

// federationUnacceptedLocalSQL identifies local events kept off the hub,
// whether refused on rejoin ("local"), withheld for a locally moved issue, or
// retired as a local-only move.
func federationUnacceptedLocalSQL(alias string) string {
	return `EXISTS (SELECT 1 FROM meta WHERE key='` + FederationAcknowledgedEventPrefix + `' || (SELECT uid FROM projects WHERE id=` + alias + `.project_id) || '.' || ` + alias + `.uid AND value IN ('local','` + federationMovedAwayMark + `','` + federationLocalMoveMark + `'))`
}

// isLocalMove reports whether a move was made outside federation. Moves from a
// federated project always carry the issue snapshot that hubs require.
func isLocalMove(payload string) bool {
	snapshot, ok := PayloadMap(jsontext.Value(payload))["snapshot"]
	return !ok || strings.TrimSpace(string(snapshot)) == "null"
}

// PreserveLocalMoveHoldsOnAdoption persists local-move protection for issues
// held in projectID before adoption deletes pre-adoption local events and
// replaces the project UID.
func PreserveLocalMoveHoldsOnAdoption(ctx context.Context, tx *sql.Tx, projectID int64, oldProjectUID, newProjectUID string) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT uid FROM (
 SELECT i.uid FROM events e
  JOIN issues i ON i.uid=e.issue_uid AND i.project_id=e.project_id
  WHERE e.project_id=$1 AND e.type='issue.moved' AND e.issue_uid IS NOT NULL
 UNION
 SELECT i.uid FROM meta m
  JOIN issues i ON i.uid=substr(m.key,length($2)+1) AND i.project_id=$1
  WHERE m.key>=$2 AND m.key<$3 AND substr(m.key,1,length($2))=$2
) c`, projectID, FederationLocalMovePrefix, federationLocalMovePrefixEnd)
	if err != nil {
		return fmt.Errorf("list issues for adoption local-move preservation: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var uids []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return err
		}
		uids = append(uids, uid)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, uid := range uids {
		holds, clock, err := localMoveHoldsProjectUIDs(ctx, tx, uid, projectID, oldProjectUID, newProjectUID)
		if err != nil {
			return err
		}
		if !holds {
			continue
		}
		raw, err := json.Marshal(preservedLocalMove{HolderProjectUID: newProjectUID, Clock: clock})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2)
 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, FederationLocalMovePrefix+uid, string(raw)); err != nil {
			return fmt.Errorf("preserve local move hold on adoption: %w", err)
		}
	}
	return nil
}

// DeletePreservedLocalMoveHold removes any preserved adoption local-move hold
// for issueUID when a later move replaces it or the issue is purged.
func DeletePreservedLocalMoveHold(ctx context.Context, exec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, issueUID string) error {
	if issueUID == "" {
		return nil
	}
	if _, err := exec.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, FederationLocalMovePrefix+issueUID); err != nil {
		return fmt.Errorf("delete preserved local move hold: %w", err)
	}
	return nil
}

// TransferPreservedLocalMoveHoldOnMove carries a local-move hold forward when
// an issue moves between two projects on the same hub while another hub still
// has history for it, and clears any stale preserved hold otherwise. Callers
// that insert a new local issue.moved event must call this before the insert
// so fromProjectID's hold is evaluated against prior history.
func TransferPreservedLocalMoveHoldOnMove(ctx context.Context, tx *sql.Tx, issueUID string, fromProjectID, toProjectID int64) error {
	if issueUID == "" {
		return nil
	}
	if fromProjectID != 0 && toProjectID != 0 && fromProjectID != toProjectID {
		holds, clock, err := localMoveHoldsProject(ctx, tx, issueUID, fromProjectID)
		if err != nil {
			return err
		}
		if holds {
			shared, err := sameNativeHub(ctx, tx, fromProjectID, toProjectID)
			if err != nil {
				return err
			}
			if shared {
				foreign, err := issueHasForeignHubHistory(ctx, tx, issueUID, fromProjectID)
				if err != nil {
					return err
				}
				if foreign {
					var toUID string
					if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, toProjectID).Scan(&toUID); err != nil {
						return err
					}
					raw, err := json.Marshal(preservedLocalMove{HolderProjectUID: toUID, Clock: clock})
					if err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2)
 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, FederationLocalMovePrefix+issueUID, string(raw)); err != nil {
						return fmt.Errorf("transfer preserved local move hold: %w", err)
					}
					return nil
				}
			}
		}
	}
	return DeletePreservedLocalMoveHold(ctx, tx, issueUID)
}

func issueHasForeignHubHistory(ctx context.Context, tx MoveRowsQuery, issueUID string, holderID int64) (bool, error) {
	sameHubUIDs, err := federationNativeHubProjectUIDs(ctx, tx, holderID)
	if err != nil {
		return false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT p.uid FROM events e
 JOIN projects p ON p.id=e.project_id
 WHERE e.issue_uid=$1`, issueUID)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return false, err
		}
		if sameHubUIDs == "" || !strings.Contains(sameHubUIDs, ","+uid+",") {
			return true, nil
		}
	}
	return false, rows.Err()
}

// TransferPreservedLocalMoveHoldsOnProjectMerge rewrites preserved local-move
// holds from sourceProjectUID to targetProjectUID when two projects merge.
func TransferPreservedLocalMoveHoldsOnProjectMerge(ctx context.Context, tx *sql.Tx, sourceProjectUID, targetProjectUID string) error {
	if sourceProjectUID == "" || targetProjectUID == "" || sourceProjectUID == targetProjectUID {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT key,value FROM meta
 WHERE key>=$1 AND key<$2 AND substr(key,1,length($1))=$1`,
		FederationLocalMovePrefix, federationLocalMovePrefixEnd)
	if err != nil {
		return fmt.Errorf("list preserved local-move holds for merge: %w", err)
	}
	type update struct {
		key string
		val string
	}
	var updates []update
	for rows.Next() {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			_ = rows.Close()
			return err
		}
		var saved preservedLocalMove
		if json.Unmarshal([]byte(raw), &saved) != nil || saved.HolderProjectUID != sourceProjectUID {
			continue
		}
		saved.HolderProjectUID = targetProjectUID
		encoded, err := json.Marshal(saved)
		if err != nil {
			_ = rows.Close()
			return err
		}
		updates = append(updates, update{key: key, val: string(encoded)})
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, u := range updates {
		if _, err := tx.ExecContext(ctx, `UPDATE meta SET value=$1 WHERE key=$2`, u.val, u.key); err != nil {
			return fmt.Errorf("rewrite preserved local-move hold on merge: %w", err)
		}
	}
	return nil
}

// localMoveHoldsProject reports whether holderID holds issueUID because of a
// local (snapshotless) move that no later local relocation has relinquished.
// Unapplied hub moves carry snapshots and originate elsewhere, so inserting
// them during reconnect or rejoin cannot drop local protection.
func localMoveHoldsProject(ctx context.Context, q MoveRowsQuery, issueUID string, holderID int64) (bool, FoldClock, error) {
	var holderUID string
	if err := q.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, holderID).Scan(&holderUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, FoldClock{}, nil
		}
		return false, FoldClock{}, err
	}
	return localMoveHoldsProjectUIDs(ctx, q, issueUID, holderID, holderUID, holderUID)
}

func localMoveHoldsProjectUIDs(ctx context.Context, q MoveRowsQuery, issueUID string, holderID int64, matchUID, altMatchUID string) (bool, FoldClock, error) {
	var localOrigin string
	if err := q.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='instance_uid'`).Scan(&localOrigin); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, FoldClock{}, err
	}
	var (
		hasLatest          bool
		hasSaved           bool
		latestID           int64
		latestMatch        bool
		latestLocal        bool
		latestClock        FoldClock
		savedMatchesHolder bool
	)
	var savedRaw string
	err := q.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, FederationLocalMovePrefix+issueUID).Scan(&savedRaw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, FoldClock{}, err
	}
	if err == nil {
		var saved preservedLocalMove
		if unmarshalErr := json.Unmarshal([]byte(savedRaw), &saved); unmarshalErr == nil && saved.HolderProjectUID != "" {
			hasLatest = true
			hasSaved = true
			latestMatch = saved.HolderProjectUID == matchUID || saved.HolderProjectUID == altMatchUID
			savedMatchesHolder = latestMatch
			latestLocal = true
			latestClock = saved.Clock
		}
	}
	rows, err := q.QueryContext(ctx, `SELECT id,project_id,origin_instance_uid,uid,payload,hlc_physical_ms,hlc_counter
 FROM events WHERE issue_uid=$1 AND type='issue.moved' ORDER BY id DESC`, issueUID)
	if err != nil {
		return false, FoldClock{}, err
	}
	defer func() { _ = rows.Close() }()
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
		if !localMove {
			if localOrigin == "" || origin != localOrigin {
				continue
			}
			// A same-hub federated move that transferred a preserved hold into
			// holderID keeps that hold and its original local-move clock.
			if savedMatchesHolder && projID == holderID {
				continue
			}
		}
		clock := FoldClock{HLCPhysicalMS: hlcMS, HLCCounter: hlcCnt, OriginInstanceUID: origin, EventUID: uid}
		cmp := CompareClock(clock, latestClock)
		if !hasLatest || cmp > 0 || (cmp == 0 && !hasSaved && id > latestID) {
			hasLatest = true
			hasSaved = false
			latestID = id
			latestMatch = projID == holderID
			latestLocal = localMove
			latestClock = clock
		}
	}
	if err := rows.Err(); err != nil {
		return false, FoldClock{}, err
	}
	if !hasLatest || !latestLocal || !latestMatch {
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
	if holderID == projectID {
		return false, FoldClock{}, nil
	}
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

func federationNativeHubKey(ctx context.Context, tx MoveQuery, projectID int64) (string, error) {
	var role string
	var hubURL sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT role,hub_url FROM federation_bindings
 WHERE project_id=$1 AND relay_config IS NULL`, projectID).Scan(&role, &hubURL)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if role == string(FederationRoleHub) {
		return "hub", nil
	}
	if role != string(FederationRoleSpoke) || !hubURL.Valid {
		return "", nil
	}
	origin, err := httpurl.CanonicalHTTPOrigin(hubURL.String)
	if err != nil || origin == "" {
		return "", nil
	}
	return "spoke:" + origin, nil
}

func sameNativeHub(ctx context.Context, tx MoveQuery, a, b int64) (bool, error) {
	first, err := federationNativeHubKey(ctx, tx, a)
	if err != nil || first == "" {
		return false, err
	}
	second, err := federationNativeHubKey(ctx, tx, b)
	return first == second, err
}

func federationNativeHubProjectUIDs(ctx context.Context, tx MoveRowsQuery, projectID int64) (string, error) {
	key, err := federationNativeHubKey(ctx, tx, projectID)
	if err != nil || key == "" {
		return "", err
	}
	var uids []string
	if key == "hub" {
		rows, err := tx.QueryContext(ctx, `SELECT p.uid FROM projects p
 JOIN federation_bindings b ON b.project_id=p.id
 WHERE b.role='hub' AND b.relay_config IS NULL`)
		if err != nil {
			return "", err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var uid string
			if err := rows.Scan(&uid); err != nil {
				return "", err
			}
			uids = append(uids, uid)
		}
		if err := rows.Err(); err != nil {
			return "", err
		}
	} else {
		origin := strings.TrimPrefix(key, "spoke:")
		rows, err := tx.QueryContext(ctx, `SELECT p.uid,b.hub_url FROM projects p
 JOIN federation_bindings b ON b.project_id=p.id
 WHERE b.role='spoke' AND b.relay_config IS NULL`)
		if err != nil {
			return "", err
		}
		defer func() { _ = rows.Close() }()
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
 FROM (
  SELECT issue_uid,project_id FROM events WHERE type='issue.moved' AND project_id<>$1
  UNION
  SELECT substr(m.key,length($2)+1),i2.project_id
   FROM meta m
   JOIN issues i2 ON i2.uid=substr(m.key,length($2)+1) AND i2.project_id<>$1
  WHERE m.key>=$2 AND m.key<$3 AND substr(m.key,1,length($2))=$2
 ) m
 JOIN issues i ON i.uid=m.issue_uid AND i.project_id=m.project_id
 JOIN projects p ON p.id=i.project_id
 WHERE EXISTS(SELECT 1 FROM events h WHERE h.issue_uid=i.uid AND h.project_id=$1)
 ORDER BY p.name,i.id`, projectID, FederationLocalMovePrefix, federationLocalMovePrefixEnd)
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
	var boundActor string
	if err := tx.QueryRowContext(ctx, `SELECT push_cursor_event_id,bound_actor FROM federation_bindings WHERE project_id=$1`, projectID).Scan(&pushCursor, &boundActor); err != nil {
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
	retireAfter := pushCursor
	if minReturned.Valid && minReturned.Int64-1 < retireAfter {
		retireAfter = minReturned.Int64 - 1
	}
	if err := retireLocalMoveEvents(ctx, tx, projectID, origin, boundActor, prefix, retireAfter); err != nil {
		return err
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
		prefix, federationAcknowledgedPrefixEnd, federationMovedAwayMark, projectID); err != nil {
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

// retireLocalMoveEvents marks snapshotless return issue.moved events in
// projectID above afterID as unpushable local moves so returning an issue from
// a private project does not stall sync asking for nonexistent source hub
// credentials. It only retires moves authored by boundActor for issues that
// already lived in projectID and received no edits while in another project,
// leaving old-actor moves for KeepFederationEventLocal and avoiding silent loss
// of private-project tasks or edits.
func retireLocalMoveEvents(ctx context.Context, tx *sql.Tx, projectID int64, origin, boundActor, ackPrefix string, afterID int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT e.uid,e.payload FROM events e
 WHERE e.project_id=$1 AND e.origin_instance_uid=$2 AND e.type='issue.moved' AND e.id>$3
 AND e.actor=$4 AND e.issue_uid IS NOT NULL
 AND EXISTS (
  SELECT 1 FROM events a
  WHERE a.issue_uid=e.issue_uid AND a.project_id=$1 AND a.id<e.id
    AND a.type IN ('issue.created','issue.snapshot')
 )
 AND NOT EXISTS (
  SELECT 1 FROM events o
  WHERE o.issue_uid=e.issue_uid AND o.project_id<>$1 AND o.type<>'issue.moved'
    AND o.id<e.id
    AND o.id>COALESCE((
      SELECT MAX(a.id) FROM events a
      WHERE a.issue_uid=e.issue_uid AND a.project_id=$1 AND a.id<e.id
    ), 0)
 )`,
		projectID, origin, afterID, boundActor)
	if err != nil {
		return fmt.Errorf("list local move events to retire: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var localMoveUIDs []string
	for rows.Next() {
		var uid, payload string
		if err := rows.Scan(&uid, &payload); err != nil {
			return err
		}
		if isLocalMove(payload) {
			localMoveUIDs = append(localMoveUIDs, uid)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, uid := range localMoveUIDs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2)
 ON CONFLICT(key) DO NOTHING`, ackPrefix+uid, federationLocalMoveMark); err != nil {
			return fmt.Errorf("retire local move event: %w", err)
		}
	}
	return nil
}

// planPreservedLocalMoveHolds finds issues in p.Issues whose local move event
// was deleted by --adopt-existing on another project, so the original hub's
// materialization leaves them in place instead of hitting a unique constraint
// or snapshot relocation error.
func planPreservedLocalMoveHolds(ctx context.Context, tx *sql.Tx, moves FederatedMoveIndex, relocations map[string]FederatedMoveDecision, p FoldProjection, projectID int64) (map[string]FederatedMoveDecision, error) {
	if len(p.Issues) == 0 {
		return nil, nil
	}
	var pendingUIDs []string
	for uid := range p.Issues {
		if _, inRelocations := relocations[uid]; inRelocations {
			continue
		}
		if _, hasMove := moves.Moves[uid]; hasMove {
			continue
		}
		pendingUIDs = append(pendingUIDs, uid)
	}
	if len(pendingUIDs) == 0 {
		return nil, nil
	}
	type row struct {
		uid      string
		holderID int64
	}
	var candidates []row
	if len(pendingUIDs) <= 8 {
		slots := make([]string, len(pendingUIDs))
		args := make([]any, 0, len(pendingUIDs)+2)
		args = append(args, FederationLocalMovePrefix, projectID)
		for i, uid := range pendingUIDs {
			slots[i] = fmt.Sprintf("$%d", i+3)
			args = append(args, FederationLocalMovePrefix+uid)
		}
		//nolint:gosec // G202: only generated placeholders enter SQL; all values are bound.
		rows, err := tx.QueryContext(ctx, `SELECT i.uid,i.project_id
 FROM meta m
 JOIN issues i ON i.uid=substr(m.key,length($1)+1) AND i.project_id<>$2
 WHERE m.key IN (`+strings.Join(slots, ",")+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("list preserved local-move holds: %w", err)
		}
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.uid, &r.holderID); err != nil {
				_ = rows.Close()
				return nil, err
			}
			candidates = append(candidates, r)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	} else {
		rows, err := tx.QueryContext(ctx, `SELECT i.uid,i.project_id
 FROM meta m
 JOIN issues i ON i.uid=substr(m.key,length($1)+1) AND i.project_id<>$3
 WHERE m.key>=$1 AND m.key<$2 AND substr(m.key,1,length($1))=$1`,
			FederationLocalMovePrefix, federationLocalMovePrefixEnd, projectID)
		if err != nil {
			return nil, fmt.Errorf("list preserved local-move holds: %w", err)
		}
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.uid, &r.holderID); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if _, inFold := p.Issues[r.uid]; !inFold {
				continue
			}
			if _, inRelocations := relocations[r.uid]; inRelocations {
				continue
			}
			if _, hasMove := moves.Moves[r.uid]; hasMove {
				continue
			}
			candidates = append(candidates, r)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	out := map[string]FederatedMoveDecision{}
	for _, c := range candidates {
		held, err := federationLocalMoveHolds(ctx, tx, c.uid, c.holderID, projectID)
		if err != nil {
			return nil, err
		}
		if held {
			out[c.uid] = FederatedMoveDecision{
				IssueUID: c.uid,
				TargetID: projectID,
				SourceID: c.holderID,
				Exists:   true,
				Joined:   false,
			}
		}
	}
	return out, nil
}

type protectedLocalMove struct {
	holderUID   string
	moveClock   FoldClock
	sameHubUIDs string
}

// FilterProtectedLocalMoveEvents excludes post-move events from foreign hubs
// when folding or linking projectIDs, so edits on an original server cannot
// overwrite or prune history for a locally moved task held in projectIDs.
func FilterProtectedLocalMoveEvents(ctx context.Context, tx MoveRowsQuery, projectIDs []int64, events []FoldEvent) ([]FoldEvent, error) {
	if len(projectIDs) == 0 || len(events) == 0 {
		return events, nil
	}
	groupUIDs := make(map[string]bool, len(projectIDs))
	for chunk := range slices.Chunk(projectIDs, 500) {
		slots := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			slots[i] = fmt.Sprintf("$%d", i+1)
			args[i] = id
		}
		//nolint:gosec // G202: only generated placeholders enter SQL; all values are bound.
		rows, err := tx.QueryContext(ctx, `SELECT uid FROM projects WHERE id IN (`+strings.Join(slots, ",")+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("list project UIDs for local-move filter: %w", err)
		}
		for rows.Next() {
			var uid string
			if err := rows.Scan(&uid); err != nil {
				_ = rows.Close()
				return nil, err
			}
			groupUIDs[uid] = true
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}
	hasExternal := false
	for _, event := range events {
		if !groupUIDs[event.ProjectUID] {
			hasExternal = true
			break
		}
	}
	if !hasExternal {
		return events, nil
	}
	allowedUIDs := groupUIDs
	if len(projectIDs) == 1 {
		sameHub, err := federationNativeHubProjectUIDs(ctx, tx, projectIDs[0])
		if err != nil {
			return nil, err
		}
		if sameHub != "" {
			allowedUIDs = make(map[string]bool, len(groupUIDs)+4)
			for uid := range groupUIDs {
				allowedUIDs[uid] = true
			}
			for uid := range strings.SplitSeq(strings.Trim(sameHub, ","), ",") {
				if uid != "" {
					allowedUIDs[uid] = true
				}
			}
		}
	}
	externalIssueUIDs := collectExternalEventIssueUIDs(events, allowedUIDs)
	if len(externalIssueUIDs) == 0 {
		return events, nil
	}
	type candidate struct {
		issueUID  string
		holderID  int64
		holderUID string
	}
	projectSet := make(map[int64]bool, len(projectIDs))
	for _, id := range projectIDs {
		projectSet[id] = true
	}
	var candidates []candidate
	for chunk := range slices.Chunk(externalIssueUIDs, 500) {
		slots := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, uid := range chunk {
			slots[i] = fmt.Sprintf("$%d", i+1)
			args[i] = uid
		}
		//nolint:gosec // G202: only generated placeholders enter SQL; all values are bound.
		rows, err := tx.QueryContext(ctx, `SELECT i.uid,i.project_id,p.uid
 FROM issues i
 JOIN projects p ON p.id=i.project_id
 WHERE i.uid IN (`+strings.Join(slots, ",")+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("list protected local-move issues for events: %w", err)
		}
		for rows.Next() {
			var c candidate
			if err := rows.Scan(&c.issueUID, &c.holderID, &c.holderUID); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if projectSet[c.holderID] {
				candidates = append(candidates, c)
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}
	if len(candidates) == 0 {
		return events, nil
	}
	var localOrigin string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='instance_uid'`).Scan(&localOrigin); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	savedByIssue := map[string]preservedLocalMove{}
	for chunk := range slices.Chunk(candidates, 500) {
		slots := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, c := range chunk {
			slots[i] = fmt.Sprintf("$%d", i+1)
			args[i] = FederationLocalMovePrefix + c.issueUID
		}
		//nolint:gosec // G202: only generated placeholders enter SQL; all values are bound.
		rows, err := tx.QueryContext(ctx, `SELECT key,value FROM meta WHERE key IN (`+strings.Join(slots, ",")+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("load preserved local-move holds for filter: %w", err)
		}
		for rows.Next() {
			var key, raw string
			if err := rows.Scan(&key, &raw); err != nil {
				_ = rows.Close()
				return nil, err
			}
			var saved preservedLocalMove
			if json.Unmarshal([]byte(raw), &saved) == nil && saved.HolderProjectUID != "" {
				savedByIssue[strings.TrimPrefix(key, FederationLocalMovePrefix)] = saved
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}
	movesByIssue := map[string][]FoldEvent{}
	for _, event := range events {
		if event.Type == "issue.moved" && event.IssueUID != "" {
			movesByIssue[event.IssueUID] = append(movesByIssue[event.IssueUID], event)
		}
	}
	sameHubByHolder := map[int64]string{}
	protected := map[string]protectedLocalMove{}
	for _, c := range candidates {
		var (
			holds bool
			clock FoldClock
			err   error
		)
		if loadedMoves := movesByIssue[c.issueUID]; len(loadedMoves) > 0 {
			saved, hasSaved := savedByIssue[c.issueUID]
			holds, clock = localMoveHoldsFromMoves(c.holderUID, localOrigin, saved, hasSaved, loadedMoves)
		} else {
			holds, clock, err = localMoveHoldsProject(ctx, tx, c.issueUID, c.holderID)
			if err != nil {
				return nil, err
			}
		}
		if !holds {
			continue
		}
		sameHub, ok := sameHubByHolder[c.holderID]
		if !ok {
			sameHub, err = federationNativeHubProjectUIDs(ctx, tx, c.holderID)
			if err != nil {
				return nil, err
			}
			sameHubByHolder[c.holderID] = sameHub
		}
		protected[c.issueUID] = protectedLocalMove{
			holderUID:   c.holderUID,
			moveClock:   clock,
			sameHubUIDs: sameHub,
		}
	}
	if len(protected) == 0 {
		return events, nil
	}
	joinedUIDs := map[string]bool{}
	hasUnmatchedMove := false
	for _, event := range events {
		if event.Type == "issue.moved" && !allowedUIDs[event.ProjectUID] {
			hasUnmatchedMove = true
			break
		}
	}
	if hasUnmatchedMove {
		rows, err := tx.QueryContext(ctx, `SELECT p.uid FROM projects p JOIN federation_bindings b ON b.project_id=p.id`)
		if err != nil {
			return nil, fmt.Errorf("list joined projects for protected local-move filter: %w", err)
		}
		for rows.Next() {
			var uid string
			if err := rows.Scan(&uid); err != nil {
				_ = rows.Close()
				return nil, err
			}
			joinedUIDs[uid] = true
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}
	filtered := make([]FoldEvent, 0, len(events))
	for _, event := range events {
		kept, ok := filterProtectedLocalMoveEvent(event, protected, joinedUIDs)
		if !ok {
			continue
		}
		filtered = append(filtered, kept)
	}
	return filtered, nil
}

func localMoveHoldsFromMoves(holderUID, localOrigin string, saved preservedLocalMove, hasSaved bool, moves []FoldEvent) (bool, FoldClock) {
	var (
		hasLatest          bool
		latestMatch        bool
		latestLocal        bool
		latestClock        FoldClock
		savedMatchesHolder bool
	)
	fromSaved := false
	if hasSaved && saved.HolderProjectUID != "" {
		hasLatest = true
		fromSaved = true
		latestMatch = saved.HolderProjectUID == holderUID
		savedMatchesHolder = latestMatch
		latestLocal = true
		latestClock = saved.Clock
	}
	for _, event := range moves {
		localMove := isLocalMove(string(event.Payload))
		if !localMove {
			if localOrigin == "" || event.OriginInstanceUID != localOrigin {
				continue
			}
			if savedMatchesHolder && event.ProjectUID == holderUID {
				continue
			}
		}
		clock := ClockOf(event)
		cmp := CompareClock(clock, latestClock)
		if !hasLatest || cmp > 0 || (cmp == 0 && !fromSaved) {
			hasLatest = true
			fromSaved = false
			latestMatch = event.ProjectUID == holderUID
			latestLocal = localMove
			latestClock = clock
		}
	}
	if !hasLatest || !latestLocal || !latestMatch {
		return false, FoldClock{}
	}
	return true, latestClock
}

func collectExternalEventIssueUIDs(events []FoldEvent, allowedUIDs map[string]bool) []string {
	seen := map[string]bool{}
	var out []string
	add := func(uid string) {
		if uid == "" || seen[uid] {
			return
		}
		seen[uid] = true
		out = append(out, uid)
	}
	for _, event := range events {
		if allowedUIDs[event.ProjectUID] {
			continue
		}
		add(event.IssueUID)
		add(event.RelatedIssueUID)
		switch event.Type {
		case "issue.linked", "issue.unlinked":
			payload := PayloadMap(event.Payload)
			for _, key := range []string{"from_uid", "to_uid", "link_from_uid", "link_to_uid"} {
				if uid, ok := StringValue(payload[key]); ok {
					add(uid)
				}
			}
		case "issue.links_changed":
			payload := PayloadMap(event.Payload)
			for _, key := range []string{"parent_set_uid", "parent_removed_uid"} {
				if uid, ok := StringValue(payload[key]); ok {
					add(uid)
				}
			}
			for _, key := range []string{
				"blocks_added_uids", "blocks_removed_uids",
				"blocked_by_added_uids", "blocked_by_removed_uids",
				"related_added_uids", "related_removed_uids",
			} {
				var uids []string
				if raw, ok := payload[key]; ok && len(raw) > 0 && string(raw) != "null" && json.Unmarshal(raw, &uids) == nil {
					for _, uid := range uids {
						add(uid)
					}
				}
			}
		case "issue.created", "issue.snapshot":
			payload := PayloadMap(event.Payload)
			if rawLinks, ok := payload["links"]; ok && len(rawLinks) > 0 && string(rawLinks) != "null" && string(rawLinks) != "[]" {
				var links []struct {
					ToIssueUID string `json:"to_issue_uid"`
				}
				if json.Unmarshal(rawLinks, &links) == nil {
					for _, link := range links {
						add(link.ToIssueUID)
					}
				}
			}
		}
	}
	return out
}

func filterProtectedLocalMoveEvent(event FoldEvent, protected map[string]protectedLocalMove, joinedUIDs map[string]bool) (FoldEvent, bool) {
	blocked := func(uid string) bool {
		if uid == "" {
			return false
		}
		p, ok := protected[uid]
		if !ok {
			return false
		}
		if event.ProjectUID == p.holderUID || strings.Contains(p.sameHubUIDs, ","+event.ProjectUID+",") {
			return false
		}
		if event.Type == "issue.moved" && !joinedUIDs[event.ProjectUID] {
			fromUID, _ := StringValue(PayloadMap(event.Payload)["from_project_uid"])
			if fromUID != "" && (fromUID == p.holderUID || strings.Contains(p.sameHubUIDs, ","+fromUID+",")) {
				return false
			}
		}
		return CompareClock(ClockOf(event), p.moveClock) > 0
	}
	if blocked(event.IssueUID) || blocked(event.RelatedIssueUID) {
		return FoldEvent{}, false
	}
	switch event.Type {
	case "issue.linked", "issue.unlinked":
		payload := PayloadMap(event.Payload)
		for _, key := range []string{"from_uid", "to_uid", "link_from_uid", "link_to_uid"} {
			if uid, ok := StringValue(payload[key]); ok && blocked(uid) {
				return FoldEvent{}, false
			}
		}
	case "issue.links_changed":
		payload := PayloadMap(event.Payload)
		changed := false
		for _, key := range []string{"parent_set_uid", "parent_removed_uid"} {
			if uid, ok := StringValue(payload[key]); ok && blocked(uid) {
				delete(payload, key)
				changed = true
			}
		}
		for _, key := range []string{
			"blocks_added_uids", "blocks_removed_uids",
			"blocked_by_added_uids", "blocked_by_removed_uids",
			"related_added_uids", "related_removed_uids",
		} {
			raw, ok := payload[key]
			if !ok || len(raw) == 0 || string(raw) == "null" {
				continue
			}
			var uids []string
			if json.Unmarshal(raw, &uids) != nil {
				continue
			}
			kept := make([]string, 0, len(uids))
			for _, uid := range uids {
				if blocked(uid) {
					changed = true
					continue
				}
				kept = append(kept, uid)
			}
			if len(kept) != len(uids) {
				if rawKept, err := json.Marshal(kept); err == nil {
					payload[key] = rawKept
				}
			}
		}
		if changed {
			if raw, err := json.Marshal(payload); err == nil {
				event.Payload = raw
			}
		}
	case "issue.created", "issue.snapshot":
		payload := PayloadMap(event.Payload)
		rawLinks, ok := payload["links"]
		if !ok || len(rawLinks) == 0 || string(rawLinks) == "null" || string(rawLinks) == "[]" {
			return event, true
		}
		var links []jsontext.Value
		if json.Unmarshal(rawLinks, &links) != nil {
			return event, true
		}
		kept := make([]jsontext.Value, 0, len(links))
		changed := false
		for _, rawLink := range links {
			var entry struct {
				ToIssueUID string `json:"to_issue_uid"`
			}
			if json.Unmarshal(rawLink, &entry) == nil && blocked(entry.ToIssueUID) {
				changed = true
				continue
			}
			kept = append(kept, rawLink)
		}
		if changed {
			if rawKept, err := json.Marshal(kept); err == nil {
				payload["links"] = rawKept
				if raw, err := json.Marshal(payload); err == nil {
					event.Payload = raw
				}
			}
		}
	}
	return event, true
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
