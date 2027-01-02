package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/httpurl"
	katauid "go.kenn.io/kata/internal/uid"
)

// MoveQuery reads one row. Transactions and stores provide it.
type MoveQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// federationMoveSupersededSQL reports whether a newer move won the fold over
// the alias issue's local moves. The fold stores its winner as the issue's
// project, so a local move still in force names that project as its
// destination. A later local move that wins keeps every earlier local move in
// force, because its destination stream needs them as predecessors. The
// concatenation keeps SQLite on the issue's (issue_uid,id) index instead of
// walking every event from this origin.
func federationMoveSupersededSQL(alias string) string {
	return `EXISTS (SELECT 1 FROM issues superseded WHERE superseded.uid=` + alias + `.issue_uid
 AND superseded.project_id<>(SELECT latest.project_id FROM events latest
 WHERE latest.issue_uid=` + alias + `.issue_uid AND latest.type='issue.moved'
 AND latest.origin_instance_uid||''=` + alias + `.origin_instance_uid
 ORDER BY latest.id DESC LIMIT 1))`
}

// FederationResetOwedEventSQL excludes events retained for issues in another project.
func FederationResetOwedEventSQL(alias string, postgres bool) string {
	return FederationUnresolvedEventSQL(alias) + ` AND NOT (` + FederationHeldEventSQL(alias) + `) AND NOT (` + FederationEventReferencesMovedIssueSQL(alias, postgres) + `)`
}

func federationLinkChangedPeersSQL(alias string, postgres bool) string {
	keys := "'parent_set_uid','parent_removed_uid','blocks_added_uids','blocks_removed_uids','blocked_by_added_uids','blocked_by_removed_uids','related_added_uids','related_removed_uids'"
	if postgres {
		return `SELECT CASE WHEN jsonb_typeof(f.value)='string' THEN f.value #>> '{}' ELSE item.uid END AS uid
 FROM jsonb_each(CASE WHEN ` + alias + `.type='issue.links_changed' THEN ` + alias + `.payload::jsonb ELSE '{}'::jsonb END) f
 LEFT JOIN LATERAL jsonb_array_elements_text(CASE WHEN jsonb_typeof(f.value)='array' THEN f.value ELSE '[]'::jsonb END) item(uid) ON true
 WHERE f.key IN (` + keys + `)`
	}
	return `SELECT CASE WHEN f.type='text' THEN f.value ELSE item.value END AS uid
 FROM json_each(CASE WHEN ` + alias + `.type='issue.links_changed' THEN ` + alias + `.payload ELSE '{}' END) f
 LEFT JOIN json_each(CASE WHEN f.type='array' THEN f.value ELSE '[]' END) item
 WHERE f.key IN (` + keys + `)`
}

// FederationEventReferencesMovedIssueSQL includes every peer in link edits.
func FederationEventReferencesMovedIssueSQL(alias string, postgres bool) string {
	peers := federationLinkChangedPeersSQL(alias, postgres)
	return `(EXISTS (SELECT 1 FROM issues i WHERE i.uid IN (` + alias + `.issue_uid,` + alias + `.related_issue_uid) AND i.project_id<>` + alias + `.project_id)
 OR (` + alias + `.type IN ('issue.linked','issue.unlinked') AND ` + alias + `.related_issue_uid IS NOT NULL AND NOT EXISTS (SELECT 1 FROM issues i WHERE i.uid=` + alias + `.related_issue_uid AND i.project_id=` + alias + `.project_id))
 OR EXISTS (SELECT 1 FROM (` + peers + `) peer WHERE peer.uid IS NOT NULL AND peer.uid<>'' AND NOT EXISTS (SELECT 1 FROM issues i WHERE i.uid=peer.uid AND i.project_id=` + alias + `.project_id)))`
}

// FederationHeldCursorPrefix identifies push cursors retained after a spoke leaves.
const FederationHeldCursorPrefix = "federation_held_cursor."

// FederationAcknowledgedEventPrefix identifies events accepted out of order.
const FederationAcknowledgedEventPrefix = "federation_acknowledged_event."

// FederationSkippedCommentPrefix identifies tasks with a comment that a
// quarantine skip kept from the hub.
const FederationSkippedCommentPrefix = "federation_skipped_comment."

// FederationAcceptedCommentPrefix retains comment identity when adoption replaces history.
const FederationAcceptedCommentPrefix = "federation_accepted_comment."

// RetainFederationAdoptedComments saves proof before adoption deletes events.
func RetainFederationAdoptedComments(ctx context.Context, tx *sql.Tx, projectID int64, projectUID, origin string, postgres bool) error {
	commentUID := `json_extract(e.payload,'$.comment_uid')`
	items := `json_each(CASE WHEN json_type(e.payload,'$.comments')='array' THEN json_extract(e.payload,'$.comments') ELSE '[]' END) item`
	itemUID := `json_extract(item.value,'$.comment_uid')`
	if postgres {
		commentUID = `e.payload::jsonb->>'comment_uid'`
		items = `jsonb_array_elements(CASE WHEN jsonb_typeof(e.payload::jsonb->'comments')='array' THEN e.payload::jsonb->'comments' ELSE '[]'::jsonb END) item(value)`
		itemUID = `item.value->>'comment_uid'`
	}
	proof := `e.project_id=$2 AND NOT ` + federationUnacceptedLocalSQL("e") + ` AND ((e.origin_instance_uid=$3 AND e.id<=COALESCE((SELECT CAST(value AS BIGINT) FROM meta WHERE key=$4),0)) OR (e.origin_instance_uid<>$3 AND NOT EXISTS (SELECT 1 FROM meta WHERE key=$5 || e.origin_instance_uid)) OR EXISTS (SELECT 1 FROM meta WHERE key=$6 || e.uid AND value='1'))`
	//nolint:gosec // SQL fragments are fixed by the backend; all values are bound.
	_, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) SELECT $1 || uid,'1' FROM (
 SELECT `+commentUID+` AS uid FROM events e WHERE `+proof+` AND e.type IN ('issue.commented','issue.comment_edited')
 UNION SELECT `+itemUID+` AS uid FROM events e CROSS JOIN `+items+` WHERE `+proof+` AND e.type IN ('issue.created','issue.snapshot','`+RepeatedImportEventType+`')
 ) comments WHERE uid IS NOT NULL AND uid<>'' ON CONFLICT(key) DO NOTHING`, FederationAcceptedCommentPrefix+projectUID+".", projectID, origin, FederationHeldCursorPrefix+projectUID, FormerInstanceUIDMetaPrefix, FederationAcknowledgedEventPrefix+projectUID+".")
	return err
}

// FederationUnresolvedEventSQL excludes events already accepted or superseded on leave,
// as well as historical imported closes restored from adoption or hub baselines.
func FederationUnresolvedEventSQL(alias string) string {
	return alias + `.type IN (` + FederationPushEventTypesSQL() + `) AND NOT ` + IsImportedCloseSQL(alias) + ` AND NOT EXISTS (SELECT 1 FROM meta WHERE key='` + FederationAcknowledgedEventPrefix + `' || (SELECT uid FROM projects WHERE id=` + alias + `.project_id) || '.' || ` + alias + `.uid)`
}

// RecordFederationAcknowledgedEvents retains exact accepted event identities.
func RecordFederationAcknowledgedEvents(ctx context.Context, tx *sql.Tx, projectID int64, uids []string) error {
	for _, uid := range uids {
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) SELECT $1 || p.uid || '.' || e.uid,$4 FROM events e JOIN projects p ON p.id=e.project_id WHERE e.project_id=$2 AND e.uid=$3 ON CONFLICT(key) DO NOTHING`, FederationAcknowledgedEventPrefix, projectID, uid, string(FederationDispositionAccepted)); err != nil {
			return err
		}
	}
	return nil
}

// IsFederationEventAcknowledged reports whether eventUID in ProjectID is
// already accepted on the hub (through the push cursor, an out-of-order
// acknowledgement marker, or a pulled remote event), excluding individually
// retained local-only events and unpushed former-instance events.
func IsFederationEventAcknowledged(ctx context.Context, q MoveQuery, projectID int64, eventUID, localOrigin string) (bool, error) {
	var acknowledged bool
	//nolint:gosec // SQL fragment uses fixed alias e; all values are bound.
	err := q.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1
		  FROM events e
		  JOIN projects p ON p.id = e.project_id
		  LEFT JOIN federation_bindings b ON b.project_id = e.project_id
		 WHERE e.project_id = $1
		   AND e.uid = $2
		   AND NOT `+federationUnacceptedLocalSQL("e")+`
		   AND (
		     (e.origin_instance_uid = $3 AND b.push_cursor_event_id IS NOT NULL AND e.id <= b.push_cursor_event_id)
		     OR (e.origin_instance_uid <> $3 AND NOT EXISTS (SELECT 1 FROM meta former WHERE former.key = $4 || e.origin_instance_uid))
		     OR EXISTS (SELECT 1 FROM meta ack WHERE ack.key = $5 || p.uid || '.' || e.uid AND ack.value = '1')
		   )
	)`, projectID, eventUID, localOrigin, FormerInstanceUIDMetaPrefix, FederationAcknowledgedEventPrefix).Scan(&acknowledged)
	return acknowledged, err
}

// FoldFederationAcknowledgedEvents advances only through consecutive accepted events.
func FoldFederationAcknowledgedEvents(ctx context.Context, tx *sql.Tx, projectID int64, origin string) error {
	var start int64
	err := tx.QueryRowContext(ctx, `SELECT push_cursor_event_id FROM federation_bindings WHERE project_id=$1`, projectID).Scan(&start)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// Find the first unresolved event once, then the last resolved one before
	// it. Asking each resolved event whether something unresolved precedes it
	// costs the square of the work delivered past a long wait.
	first := int64(math.MaxInt64)
	err = tx.QueryRowContext(ctx, `SELECT e.id FROM events e WHERE e.project_id=$1 AND e.origin_instance_uid=$2 AND e.id>$3 AND `+FederationUnresolvedEventSQL("e")+` ORDER BY e.id LIMIT 1`, projectID, origin, start).Scan(&first)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var cursor int64
	err = tx.QueryRowContext(ctx, `SELECT e.id FROM events e WHERE e.project_id=$1 AND e.origin_instance_uid=$2 AND e.id>$3 AND e.id<$4 AND EXISTS (SELECT 1 FROM meta WHERE key=$5 || (SELECT uid FROM projects WHERE id=e.project_id) || '.' || e.uid) ORDER BY e.id DESC LIMIT 1`, projectID, origin, start, first, FederationAcknowledgedEventPrefix).Scan(&cursor)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if cursor > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE federation_bindings SET push_cursor_event_id=$1 WHERE project_id=$2 AND push_cursor_event_id<$1`, cursor, projectID); err != nil {
			return err
		}
	}
	return nil
}

// FederationLeaveFenceExists reports whether departure was already prepared.
func FederationLeaveFenceExists(ctx context.Context, tx *sql.Tx, projectID int64) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE key=$1 || (SELECT uid FROM projects WHERE id=$2))`, FederationLeaveFencePrefix, projectID).Scan(&exists)
	return exists, err
}

// PrepareFederationLeaveFence saves the moves approved for retirement at leave.
func PrepareFederationLeaveFence(ctx context.Context, tx *sql.Tx, projectID int64, origin string) error {
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		return err
	}
	moves, err := supersededFederationMoves(ctx, tx, projectUID, origin)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(moves)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO NOTHING`, FederationLeaveFencePrefix+projectUID, string(raw))
	return err
}

func supersededFederationMoves(ctx context.Context, tx *sql.Tx, projectUID, origin string) (map[string][]string, error) {
	//nolint:gosec // G202: the SQL fragment uses a fixed alias; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT p.uid,e.uid,e.payload FROM events e JOIN federation_bindings b ON b.project_id=e.project_id JOIN projects p ON p.id=e.project_id WHERE e.type='issue.moved' AND e.origin_instance_uid=$1 AND e.id>b.push_cursor_event_id AND b.role='spoke' AND b.relay_config IS NULL AND `+federationMoveSupersededSQL("e"), origin)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	moves := map[string][]string{}
	for rows.Next() {
		var destination, uid, payload string
		if err := rows.Scan(&destination, &uid, &payload); err != nil {
			return nil, err
		}
		if from, _ := StringValue(PayloadMap([]byte(payload))["from_project_uid"]); from == projectUID {
			moves[destination] = append(moves[destination], uid)
		}
	}
	return moves, rows.Err()
}

// RetainFederationHeldCursor records the cursor and retired moves before leave.
func RetainFederationHeldCursor(ctx context.Context, tx *sql.Tx, projectID int64, projectUID, origin string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) SELECT $1,CAST(push_cursor_event_id AS TEXT) FROM federation_bindings WHERE project_id=$2 ON CONFLICT(key) DO UPDATE SET value=CASE WHEN CAST(meta.value AS BIGINT)>CAST(excluded.value AS BIGINT) THEN meta.value ELSE excluded.value END`, FederationHeldCursorPrefix+projectUID, projectID)
	if err != nil {
		return err
	}
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, FederationLeaveFencePrefix+projectUID).Scan(&raw)
	var moves map[string][]string
	if errors.Is(err, sql.ErrNoRows) {
		moves, err = supersededFederationMoves(ctx, tx, projectUID, origin)
	} else if err == nil {
		err = json.Unmarshal([]byte(raw), &moves)
	}
	if err != nil {
		return err
	}
	for destinationUID, uids := range moves {
		var destination int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE uid=$1`, destinationUID).Scan(&destination); errors.Is(err, sql.ErrNoRows) {
			continue
		} else if err != nil {
			return err
		}
		if err := RecordFederationAcknowledgedEvents(ctx, tx, destination, uids); err != nil {
			return err
		}
	}
	return nil
}

// PreserveFederationLeaveFenceOnStop keeps preparation when only transport stops.
func PreserveFederationLeaveFenceOnStop(previous *FederationBinding, next FederationBinding) bool {
	return previous != nil && previous.IsDirectSpoke() && next.IsDirectSpoke() && !next.Enabled && !next.PushEnabled && previous.HubURL == next.HubURL && previous.HubProjectID == next.HubProjectID && previous.HubProjectUID == next.HubProjectUID && previous.Actor == next.Actor && previous.AllowInsecure == next.AllowInsecure
}

// KeepFederationProgress gives next the sync progress and push setting that the
// store holds now.
func KeepFederationProgress(previous, next *FederationBinding, stopPush bool) error {
	if previous == nil {
		return ErrNotFound
	}
	next.ReplayHorizonEventID = previous.ReplayHorizonEventID
	next.PullCursorEventID = previous.PullCursorEventID
	next.PushCursorEventID = previous.PushCursorEventID
	next.PushEnabled = previous.PushEnabled && !stopPush
	return nil
}

// HoldFederationPushOnStop keeps unsent edits for the next push when a joined
// direct spoke stops pushing. It leaves the project as a leave followed by a
// rejoin without push does, and refuses for the same owed moves as a leave.
func HoldFederationPushOnStop(ctx context.Context, tx *sql.Tx, previous *FederationBinding, next FederationBinding, origin string) error {
	if previous == nil || !previous.IsDirectSpoke() || !previous.Enabled || !previous.PushEnabled ||
		!next.IsDirectSpoke() || !next.Enabled || next.PushEnabled {
		return nil
	}
	if err := CheckFederationMoveSourceLifecycle(ctx, tx, previous.ProjectID, origin, true); err != nil {
		return err
	}
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, previous.ProjectID).Scan(&projectUID); err != nil {
		return err
	}
	return RetainFederationHeldCursor(ctx, tx, previous.ProjectID, projectUID, origin)
}

// FederationPushWaitsAfterSQL returns the event ID of project $1 after which
// local events wait for the hub, besides those after the push cursor. While push
// is off, only events held for the next push wait.
func FederationPushWaitsAfterSQL() string {
	return `COALESCE((SELECT CAST(m.value AS BIGINT) FROM meta m JOIN projects p ON m.key='` + FederationHeldCursorPrefix + `' || p.uid WHERE p.id=$1),
 (SELECT 9223372036854775807 FROM federation_bindings WHERE project_id=$1 AND role='spoke' AND push_enabled=0), 0)`
}

// CheckHeldFederationReset refuses a reset that would delete issues moved into
// the project, new issues with cross-project history, or snapshots from
// adopting it that wait for a push that is off. It applies only when a push
// cursor is held, so never to a project that did not push before. The reset
// keeps single-project unsent creations and other waiting edits.
func CheckHeldFederationReset(ctx context.Context, q MoveQuery, projectID int64, origin string, postgres bool) error {
	var pending bool
	//nolint:gosec // G202: the SQL fragments use a fixed alias; values are bound.
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e JOIN federation_bindings b ON b.project_id=e.project_id
 JOIN projects p ON p.id=e.project_id JOIN meta held ON held.key='`+FederationHeldCursorPrefix+`' || p.uid
 WHERE e.project_id=$1 AND e.origin_instance_uid=$2 AND e.id>b.push_cursor_event_id
 AND e.id>`+FederationPushWaitsAfterSQL()+` AND `+FederationResetOwedEventSQL("e", postgres)+`
 AND NOT `+federationHeldCreationSQL("e")+`)`, projectID, origin).Scan(&pending)
	if err == nil && pending {
		err = fmt.Errorf("%w: push is off and the hub has not received an issue moved into this project, an issue with cross-project history, or snapshots from adopting it; join again with --push. To keep an issue private instead, leave, move it to a project that is not shared, and join again", ErrFederationResetBlockedByPendingPush)
	}
	return err
}

// AcknowledgeReturnedEvents records this spoke's own events that a hub sent back
// while push is off. A project with push off creates nothing, so they are not
// unsent work, although their new event IDs lie past the held cursor.
func AcknowledgeReturnedEvents(ctx context.Context, tx *sql.Tx, origin string, events []RemoteEvent, inserted []bool) error {
	for i, event := range events {
		if !inserted[i] || event.OriginInstanceUID != origin {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) SELECT $1 || p.uid || '.' || e.uid,'1'
 FROM events e JOIN projects p ON p.id=e.project_id JOIN meta held ON held.key=$2 || p.uid
 JOIN federation_bindings b ON b.project_id=p.id AND b.role='spoke' AND b.push_enabled=0
 WHERE e.uid=$3 ON CONFLICT(key) DO NOTHING`, FederationAcknowledgedEventPrefix, FederationHeldCursorPrefix, event.EventUID); err != nil {
			return err
		}
	}
	return nil
}

// RestoreFederationPushCursor preserves offline edits when push resumes.
func RestoreFederationPushCursor(ctx context.Context, tx *sql.Tx, projectID, cursor, bindingCursor int64) (int64, error) {
	var held int64
	err := tx.QueryRowContext(ctx, `SELECT CAST(m.value AS BIGINT) FROM meta m JOIN projects p ON m.key=$1 || p.uid WHERE p.id=$2`, FederationHeldCursorPrefix, projectID).Scan(&held)
	if errors.Is(err, sql.ErrNoRows) {
		return cursor, nil
	}
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1 || (SELECT uid FROM projects WHERE id=$2)`, FederationHeldCursorPrefix, projectID)
	return max(held, bindingCursor), err
}

// federationKeptLocalSQL identifies events the hub refused after rejoin.
func federationKeptLocalSQL(alias string) string {
	return federationDispositionInSQL(alias, FederationDispositionLocalOnly)
}

// FederationKeptIssue reports whether a task's creation or move is retained locally.
func FederationKeptIssue(ctx context.Context, q MoveQuery, projectID int64, issueUID string) (bool, error) {
	var kept bool
	//nolint:gosec // G202: the SQL fragments use fixed aliases; values are bound.
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e WHERE e.project_id=$1 AND e.issue_uid=$2 AND ((e.type IN ('issue.created','issue.snapshot','issue.moved') AND `+federationKeptLocalSQL("e")+`) OR (`+federationSkippedDispositionSQL("e")+` AND `+federationUnsentCreationSQL("e")+`)))`, projectID, issueUID).Scan(&kept)
	return kept, err
}

// CheckFederationKeptIssueMove blocks moves involving a project with retained
// rejoin local-only events on surviving tasks, and moves of any task with
// unshared local-only or skipped history, a skipped comment, or a skipped link
// to another task. A move sends the full task including comments and links, and
// unshared events can sit in a former project or be gone.
func CheckFederationKeptIssueMove(ctx context.Context, q MoveQuery, issueUID string, from, to int64, postgres bool) error {
	var blocked bool
	unshared := federationUnsharedDispositionSQL("e") + ` AND ` + federationLiveKeptEventSQL("e", postgres)
	//nolint:gosec // G202: the SQL fragments use fixed aliases; values are bound.
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE key=$1)
 OR EXISTS(SELECT 1 FROM events e WHERE e.issue_uid=$2 AND `+unshared+`)
 OR EXISTS(SELECT 1 FROM events e WHERE e.related_issue_uid=$2 AND `+unshared+`)
 OR EXISTS(SELECT 1 FROM links l JOIN events e ON e.issue_uid=CASE WHEN l.from_issue_uid=$2 THEN l.to_issue_uid ELSE l.from_issue_uid END
 WHERE (l.from_issue_uid=$2 OR l.to_issue_uid=$2) AND `+unshared+`
 AND (e.type='issue.created' OR (e.type='issue.links_changed' AND EXISTS(SELECT 1 FROM (`+federationLinkChangedPeersSQL("e", postgres)+`) peer WHERE peer.uid=$2))))`, FederationSkippedCommentPrefix+issueUID, issueUID).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return errors.Join(ErrFederatedMoveUnsupported, ErrFederatedMoveUnsharedHistory)
	}
	for _, projectID := range []int64{from, to} {
		kept, err := hasLiveLocalOnlyFederationEvents(ctx, q, projectID, postgres)
		if err != nil {
			return err
		}
		if kept {
			return errors.Join(ErrFederatedMoveUnsupported, ErrFederatedMoveUnsharedHistory)
		}
	}
	return nil
}

// KeepFederationEventLocalTx records the hub's refusal for an old-actor event.
func KeepFederationEventLocalTx(ctx context.Context, tx *sql.Tx, projectID, eventID int64, origin string) (bool, error) {
	return keepFederationWithDispositionTx(ctx, tx, projectID, eventID, origin, FederationDispositionLocalOnly, `EXISTS (SELECT 1 FROM federation_bindings b WHERE b.project_id=e.project_id AND b.bound_actor<>e.actor) AND e.type IN (`+FederationPushEventTypesSQL()+`)`)
}

func federationLocalOnlyDependentSQL(postgres bool) string {
	definitionUID := `json_extract(root.payload,'$.uid')=json_extract(e.payload,'$.uid')`
	if postgres {
		definitionUID = `root.payload::jsonb->>'uid'=e.payload::jsonb->>'uid'`
	}
	return `EXISTS (SELECT 1 FROM events root WHERE root.project_id=e.project_id AND ` + federationKeptLocalSQL("root") + ` AND ((root.issue_uid=e.issue_uid AND root.type IN ('issue.created','issue.snapshot','issue.moved')) OR (((e.type IN ('cron.workflow.updated','cron.workflow.deleted','cron.workflow.restored') AND root.type IN ('cron.workflow.created','cron.workflow.snapshot')) OR (e.type IN ('cron.job.updated','cron.job.deleted','cron.job.restored') AND root.type IN ('cron.job.created','cron.job.snapshot')) OR (e.type='cron.run.observed' AND root.type IN ('cron.run.observed','cron.run.snapshot'))) AND ` + definitionUID + `)))`
}

func federationSkippedCreationDependentSQL() string {
	return `EXISTS (SELECT 1 FROM events root WHERE root.project_id=e.project_id AND ` + federationSkippedDispositionSQL("root") + ` AND root.issue_uid=e.issue_uid AND ` + federationUnsentCreationSQL("root") + `)`
}

// KeepFederationDependentLocalTx records a hub refusal for local-only or
// skipped-creation history, preserving each root's own disposition so a later
// edit to a skipped task does not turn on project-wide rejoin move blocking.
func KeepFederationDependentLocalTx(ctx context.Context, tx *sql.Tx, projectID, eventID int64, origin string, postgres bool) (bool, error) {
	kept, err := keepFederationWithDispositionTx(ctx, tx, projectID, eventID, origin, FederationDispositionLocalOnly, federationLocalOnlyDependentSQL(postgres))
	if err != nil || kept {
		return kept, err
	}
	return keepFederationWithDispositionTx(ctx, tx, projectID, eventID, origin, FederationDispositionSkipped, federationSkippedCreationDependentSQL())
}

// KeepFederationCommentDependentLocalTx retains edits and replies to local comments.
func KeepFederationCommentDependentLocalTx(ctx context.Context, tx *sql.Tx, projectID, eventID int64, origin string, postgres bool) (bool, error) {
	return keepFederationWithDispositionTx(ctx, tx, projectID, eventID, origin, FederationDispositionLocalOnly, federationCommentDependentSQL(postgres))
}

func federationCommentDependentSQL(postgres bool) string {
	match := `((e.type='issue.comment_edited' AND root.issue_uid=e.issue_uid AND json_extract(root.payload,'$.comment_uid')=json_extract(e.payload,'$.comment_uid')) OR (e.type='issue.commented' AND json_extract(root.payload,'$.comment_uid')=json_extract(e.payload,'$.reply_to_uid')))`
	commentUID := `CASE WHEN e.type='issue.comment_edited' THEN json_extract(e.payload,'$.comment_uid') ELSE json_extract(e.payload,'$.reply_to_uid') END`
	items := `json_each(CASE WHEN json_type(root.payload,'$.comments')='array' THEN json_extract(root.payload,'$.comments') ELSE '[]' END) item`
	itemUID := `json_extract(item.value,'$.comment_uid')`
	proofUID := `json_extract(proof.payload,'$.comment_uid')`
	proofItems := `json_each(CASE WHEN json_type(proof.payload,'$.comments')='array' THEN json_extract(proof.payload,'$.comments') ELSE '[]' END) item`
	if postgres {
		match = `((e.type='issue.comment_edited' AND root.issue_uid=e.issue_uid AND root.payload::jsonb->>'comment_uid'=e.payload::jsonb->>'comment_uid') OR (e.type='issue.commented' AND root.payload::jsonb->>'comment_uid'=e.payload::jsonb->>'reply_to_uid'))`
		commentUID = `CASE WHEN e.type='issue.comment_edited' THEN e.payload::jsonb->>'comment_uid' ELSE e.payload::jsonb->>'reply_to_uid' END`
		items = `jsonb_array_elements(CASE WHEN jsonb_typeof(root.payload::jsonb->'comments')='array' THEN root.payload::jsonb->'comments' ELSE '[]'::jsonb END) item(value)`
		itemUID = `item.value->>'comment_uid'`
		proofUID = `proof.payload::jsonb->>'comment_uid'`
		proofItems = `jsonb_array_elements(CASE WHEN jsonb_typeof(proof.payload::jsonb->'comments')='array' THEN proof.payload::jsonb->'comments' ELSE '[]'::jsonb END) item(value)`
	}
	accepted := `(EXISTS (SELECT 1 FROM meta WHERE key='` + FederationAcceptedCommentPrefix + `' || (SELECT uid FROM projects WHERE id=e.project_id) || '.' || ` + commentUID + ` AND value='1') OR EXISTS (SELECT 1 FROM events proof WHERE proof.project_id=e.project_id AND ((proof.type IN ('issue.commented','issue.comment_edited') AND ` + proofUID + `=` + commentUID + `) OR (proof.type IN ('issue.created','issue.snapshot','` + RepeatedImportEventType + `') AND EXISTS (SELECT 1 FROM ` + proofItems + ` WHERE ` + itemUID + `=` + commentUID + `))) AND NOT ` + federationKeptLocalSQL("proof") + ` AND ((proof.origin_instance_uid<>$4 AND NOT EXISTS (SELECT 1 FROM meta former WHERE former.key='` + FormerInstanceUIDMetaPrefix + `' || proof.origin_instance_uid)) OR EXISTS (SELECT 1 FROM meta accepted WHERE accepted.key='` + FederationAcknowledgedEventPrefix + `' || (SELECT uid FROM projects WHERE id=proof.project_id) || '.' || proof.uid AND accepted.value='1'))))`
	condition := `EXISTS (SELECT 1 FROM events root WHERE root.project_id=e.project_id AND ` + federationKeptLocalSQL("root") + ` AND ((root.type='issue.commented' AND ` + match + `) OR (root.type IN ('issue.snapshot','issue.created') AND e.type IN ('issue.comment_edited','issue.commented') AND EXISTS (SELECT 1 FROM ` + items + ` WHERE ` + itemUID + `=` + commentUID + `))) AND NOT ` + accepted + `)`
	return condition
}

func keepFederationWithDispositionTx(ctx context.Context, tx *sql.Tx, projectID, eventID int64, origin string, disposition FederationEventDisposition, condition string) (bool, error) {
	//nolint:gosec // G202: SQL fragments use fixed aliases; values are bound.
	res, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value)
 SELECT $1 || p.uid || '.' || e.uid,$5 FROM events e JOIN projects p ON p.id=e.project_id
 WHERE e.project_id=$2 AND e.id=$3 AND e.origin_instance_uid=$4
 AND `+condition+`
 ON CONFLICT(key) DO NOTHING`, FederationAcknowledgedEventPrefix, projectID, eventID, origin, string(disposition))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value)
 SELECT $1 || e.issue_uid,'1' FROM events e
 WHERE e.project_id=$2 AND e.id=$3 AND e.issue_uid IS NOT NULL
 AND e.type IN ('issue.commented','issue.comment_edited','issue.created','issue.snapshot','`+RepeatedImportEventType+`')
 AND EXISTS (SELECT 1 FROM comments c JOIN issues i ON i.id=c.issue_id WHERE i.uid=e.issue_uid)
 ON CONFLICT(key) DO NOTHING`, FederationSkippedCommentPrefix, projectID, eventID); err != nil {
		return false, err
	}
	return true, FoldFederationAcknowledgedEvents(ctx, tx, projectID, origin)
}

// federationNeverMovedSQL reports that the alias event's task has all its
// history in one project.
func federationNeverMovedSQL(alias string) string {
	return `NOT EXISTS (SELECT 1 FROM events other WHERE other.issue_uid=` + alias + `.issue_uid AND (other.type='issue.moved' OR other.project_id<>` + alias + `.project_id))`
}

// federationUnsentCreationSQL selects creations of tasks that never moved and
// that no other instance has touched. The caller excludes creations the hub
// acknowledged. A push whose reply was lost still counts as unsent.
func federationUnsentCreationSQL(alias string) string {
	return alias + `.type='issue.created' AND ` + federationNeverMovedSQL(alias) + `
 AND NOT EXISTS (SELECT 1 FROM events other WHERE other.issue_uid=` + alias + `.issue_uid AND other.origin_instance_uid<>` + alias + `.origin_instance_uid)`
}

// federationHeldCreationSQL selects unsent creations that a read-only rejoin
// holds. The query binds this spoke's instance UID as $2.
func federationHeldCreationSQL(alias string) string {
	return `(` + alias + `.origin_instance_uid=$2 AND ` + federationUnsentCreationSQL(alias) + `
 AND ` + federationAfterHeldCursorSQL(alias) + ` AND ` + FederationUnresolvedEventSQL(alias) + `
 AND NOT EXISTS (SELECT 1 FROM federation_bindings b WHERE b.project_id=` + alias + `.project_id AND b.push_cursor_event_id>=` + alias + `.id))`
}

func federationAfterHeldCursorSQL(alias string) string {
	return `EXISTS (SELECT 1 FROM projects p JOIN meta h ON h.key='` + FederationHeldCursorPrefix + `' || p.uid
 WHERE p.id=` + alias + `.project_id AND CASE WHEN h.key='` + FederationHeldCursorPrefix + `' || p.uid THEN CAST(h.value AS BIGINT) END<` + alias + `.id)`
}

// HasFederationEventsToRestore reports whether a reset left local-only,
// retained skipped, or held-creation events that must be rebuilt into rows.
func HasFederationEventsToRestore(ctx context.Context, tx *sql.Tx, projectID int64, origin string) (bool, error) {
	var restore bool
	//nolint:gosec // G202: only fixed literals are joined; values are bound.
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM projects p JOIN meta m ON m.key >= $2 || p.uid AND m.key < $2 || p.uid || 'z' AND substr(m.key,1,length($2 || p.uid || '.'))=$2 || p.uid || '.' JOIN events e ON +e.project_id=p.id AND e.uid=substr(m.key,length($2 || p.uid || '.')+1) WHERE p.id=$1 AND m.value IN ('`+string(FederationDispositionLocalOnly)+`','`+string(FederationDispositionSkipped)+`','`+string(federationDispositionSkippedKept)+`'))`, projectID, FederationAcknowledgedEventPrefix).Scan(&restore); err != nil || restore {
		return restore, err
	}
	//nolint:gosec // G202: the SQL fragment uses a fixed alias; values are bound.
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM events e WHERE e.project_id=$1 AND `+federationHeldCreationSQL("e")+`)`, projectID, origin).Scan(&restore)
	return restore, err
}

// HasKeptFederationEvents reports whether a project has rejoin local-only events.
func HasKeptFederationEvents(ctx context.Context, q MoveQuery, projectID int64) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM projects p JOIN meta m ON m.key >= $2 || p.uid AND m.key < $2 || p.uid || 'z' AND substr(m.key,1,length($2 || p.uid || '.'))=$2 || p.uid || '.' JOIN events e ON +e.project_id=p.id AND e.uid=substr(m.key,length($2 || p.uid || '.')+1) WHERE p.id=$1 AND m.value=$3)`, projectID, FederationAcknowledgedEventPrefix, string(FederationDispositionLocalOnly)).Scan(&exists)
	return exists, err
}

// hasLiveLocalOnlyFederationEvents reports whether a project has rejoin
// local-only events for surviving tasks and link peers (or non-issue events).
// Retained events left behind for purged tasks do not block unrelated moves.
func hasLiveLocalOnlyFederationEvents(ctx context.Context, q MoveQuery, projectID int64, postgres bool) (bool, error) {
	var exists bool
	//nolint:gosec // G202: the SQL fragments use fixed aliases; values are bound.
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM projects p JOIN meta m ON m.key >= $2 || p.uid AND m.key < $2 || p.uid || 'z' AND substr(m.key,1,length($2 || p.uid || '.'))=$2 || p.uid || '.' JOIN events e ON +e.project_id=p.id AND e.uid=substr(m.key,length($2 || p.uid || '.')+1) WHERE p.id=$1 AND m.value=$3 AND `+federationLiveKeptEventSQL("e", postgres)+`)`, projectID, FederationAcknowledgedEventPrefix, string(FederationDispositionLocalOnly)).Scan(&exists)
	return exists, err
}

func federationLiveKeptEventSQL(alias string, postgres bool) string {
	return `(` + alias + `.issue_uid IS NULL OR (EXISTS (SELECT 1 FROM issues i WHERE i.uid=` + alias + `.issue_uid) AND (` +
		alias + `.type NOT IN ('issue.linked','issue.unlinked','issue.links_changed')` +
		` OR (` + alias + `.type IN ('issue.linked','issue.unlinked') AND EXISTS (SELECT 1 FROM issues r WHERE r.uid=` + alias + `.related_issue_uid))` +
		` OR (` + alias + `.type='issue.links_changed' AND EXISTS (SELECT 1 FROM (` + federationLinkChangedPeersSQL(alias, postgres) + `) peer WHERE peer.uid IS NOT NULL AND peer.uid<>'' AND EXISTS (SELECT 1 FROM issues r WHERE r.uid=peer.uid))))))`
}

// CheckFederationMoveSourceLifecycle keeps a native source joined while a
// destination still owes a locally authored move that needs its credential.
func CheckFederationMoveSourceLifecycle(ctx context.Context, tx *sql.Tx, projectID int64, originInstanceUID string, leaving bool) error {
	var sourceUID string
	err := tx.QueryRowContext(ctx, `SELECT p.uid FROM projects p
 JOIN federation_bindings b ON b.project_id=p.id
 WHERE p.id=$1 AND b.role='spoke' AND b.relay_config IS NULL`, projectID).Scan(&sourceUID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if leaving {
		var fenced bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE key=$1)`, FederationLeaveFencePrefix+sourceUID).Scan(&fenced); err != nil {
			return err
		}
		if fenced {
			return nil
		}
	}
	// A paused destination retains its owed move and may resume. Its durable
	// acknowledgment cursor, rather than its current push flag, releases source
	// authority for teardown. Leaving retains a held cursor for superseded moves.
	hasSupersededMove := false
	//nolint:gosec // The SQL fragment uses a fixed alias.
	rows, err := tx.QueryContext(ctx, `SELECT e.payload, `+federationMoveSupersededSQL("e")+` FROM events e
 JOIN federation_bindings b ON b.project_id=e.project_id
 WHERE e.type='issue.moved' AND e.origin_instance_uid=$1
 AND b.role='spoke' AND b.relay_config IS NULL
 AND e.id>b.push_cursor_event_id AND `+FederationUnresolvedEventSQL("e"), originInstanceUID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var payload string
		var superseded bool
		if err := rows.Scan(&payload, &superseded); err != nil {
			return err
		}
		if fromUID, _ := StringValue(PayloadMap([]byte(payload))["from_project_uid"]); fromUID == sourceUID {
			if leaving && superseded {
				hasSupersededMove = true
				continue
			}
			return fmt.Errorf("%w: sync pending issue moves in destination projects, then retry source leave or archive", ErrFederationResetBlockedByPendingPush)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	pending, err := federationMoveSourceHasPendingEvents(ctx, tx, projectID, originInstanceUID, hasSupersededMove)
	if err != nil {
		return err
	}
	if pending {
		return fmt.Errorf("%w: sync pending events for moved issues before source leave or archive", ErrFederationResetBlockedByPendingPush)
	}
	return nil
}

// federationMoveSourceHasPendingEvents protects history that remains in a
// former project stream after the issue itself has moved. The destination's
// acknowledgement of issue.moved cannot acknowledge earlier source updates
// or comments in that separate stream.
func federationMoveSourceHasPendingEvents(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	originInstanceUID string,
	leaving bool,
) (bool, error) {
	movedIssueEvents := `SELECT EXISTS(SELECT 1 FROM events e
 JOIN federation_bindings b ON b.project_id=e.project_id
 JOIN issues i ON i.uid=e.issue_uid AND i.project_id<>e.project_id
 WHERE e.project_id=$1 AND e.origin_instance_uid=$2`
	var pending bool
	if !leaving {
		if err := tx.QueryRowContext(ctx, movedIssueEvents+` AND e.id>b.push_cursor_event_id
 AND `+FederationUnresolvedEventSQL("e")+`)`,
			projectID, originInstanceUID).Scan(&pending); err != nil {
			return false, err
		}
		if pending {
			return true, nil
		}
	}

	rows, err := tx.QueryContext(ctx, `SELECT event_uids FROM federation_quarantine
 WHERE project_id=$1 AND direction='push' AND skipped_at IS NULL`, projectID)
	if err != nil {
		return false, err
	}
	quarantined := map[string]struct{}{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			_ = rows.Close()
			return false, err
		}
		var eventUIDs []string
		if err := json.Unmarshal([]byte(raw), &eventUIDs); err != nil {
			_ = rows.Close()
			return false, err
		}
		for _, eventUID := range eventUIDs {
			quarantined[eventUID] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	if len(quarantined) == 0 {
		return false, nil
	}

	eventUIDs := make([]string, 0, len(quarantined))
	for eventUID := range quarantined {
		eventUIDs = append(eventUIDs, eventUID)
	}
	for start := 0; start < len(eventUIDs); start += 500 {
		end := min(start+500, len(eventUIDs))
		args := []any{projectID, originInstanceUID}
		placeholders := make([]string, 0, end-start)
		for _, eventUID := range eventUIDs[start:end] {
			args = append(args, eventUID)
			placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)))
		}
		query := movedIssueEvents + ` AND e.type IN (` + FederationPushEventTypesSQL() + `)
 AND e.uid IN (` + strings.Join(placeholders, ",") + `))`
		if err := tx.QueryRowContext(ctx, query, args...).Scan(&pending); err != nil {
			return false, err
		}
		if pending {
			return true, nil
		}
	}
	return false, nil
}

// CheckFederatedIssueMove allows local projects, or two active bindings in one
// hub group. Hub bindings belong to this daemon; spoke bindings name an origin.
func CheckFederatedIssueMove(ctx context.Context, q MoveQuery, from, to int64) error {
	type binding struct {
		role, hub, actor string
		enabled, relay   bool
	}
	read := func(id int64) (binding, error) {
		var b binding
		var enabled int
		err := q.QueryRowContext(ctx, `SELECT b.role,b.hub_url,b.enabled,b.bound_actor,
 (b.relay_config IS NOT NULL OR EXISTS(SELECT 1 FROM federation_enrollments e
 WHERE e.project_id=b.project_id AND e.relay_protocol_version=1 AND e.revoked_at IS NULL))
 FROM federation_bindings b WHERE b.project_id=$1`, id).Scan(&b.role, &b.hub, &enabled, &b.actor, &b.relay)
		b.enabled = enabled == 1
		return b, err
	}
	a, ae := read(from)
	b, be := read(to)
	if errors.Is(ae, sql.ErrNoRows) && errors.Is(be, sql.ErrNoRows) {
		return nil
	}
	for _, err := range []error{ae, be} {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if ae == nil && be == nil && a.enabled && b.enabled && !a.relay && !b.relay && a.role == b.role {
		if a.role == string(FederationRoleHub) {
			return nil
		}
		if a.role == string(FederationRoleSpoke) && strings.TrimSpace(a.actor) == strings.TrimSpace(b.actor) {
			origin := func(raw string) string {
				u, err := url.Parse(raw)
				if err != nil || u.Hostname() == "" {
					return ""
				}
				scheme := strings.ToLower(u.Scheme)
				port := u.Port()
				if port == "" {
					switch scheme {
					case "https":
						port = "443"
					case "http":
						port = "80"
					default:
						return ""
					}
				}
				return scheme + "://" + strings.ToLower(u.Hostname()) + ":" + port
			}
			if x := origin(a.hub); x != "" && x == origin(b.hub) {
				return nil
			}
		}
	}
	return errors.Join(ErrFederatedReadOnly, ErrFederatedMoveUnsupported)
}

// FederationMoveProjects checks the normal move envelope and its existing
// snapshot format. Both local replicas must be joined before accepting a move.
func FederationMoveProjects(ctx context.Context, tx *sql.Tx, routeID int64, e RemoteEvent) (int64, int64, error) {
	return federationMoveProjects(ctx, tx, routeID, e, false)
}

func federationMoveProjects(ctx context.Context, tx *sql.Tx, routeID int64, e RemoteEvent, historical bool) (int64, int64, error) {
	var payload struct {
		IssueUID, FromProjectUID, ToProjectUID, ToShortID string
		Snapshot                                          struct {
			UID string `json:"uid"`
		}
	}
	// The field names on the wire use underscores.
	m := PayloadMap(e.Payload)
	payload.IssueUID, _ = StringValue(m["issue_uid"])
	payload.FromProjectUID, _ = StringValue(m["from_project_uid"])
	payload.ToProjectUID, _ = StringValue(m["to_project_uid"])
	payload.ToShortID, _ = StringValue(m["to_short_id"])
	if err := json.Unmarshal(m["snapshot"], &payload.Snapshot); err != nil {
		return 0, 0, fmt.Errorf("%w: move missing snapshot", ErrFederationIngestValidation)
	}
	if e.IssueUID == nil || payload.IssueUID != *e.IssueUID || payload.Snapshot.UID != payload.IssueUID || !katauid.Valid(payload.FromProjectUID) || !katauid.Valid(payload.ToProjectUID) || payload.FromProjectUID == payload.ToProjectUID || e.ProjectUID != payload.ToProjectUID || payload.ToShortID == "" {
		return 0, 0, fmt.Errorf("%w: invalid move payload", ErrFederationIngestValidation)
	}
	lookup := func(uid string) (int64, error) {
		var id int64
		query := `SELECT id FROM projects WHERE uid=$1`
		if !historical {
			query += ` AND deleted_at IS NULL`
		}
		err := tx.QueryRowContext(ctx, query, uid).Scan(&id)
		if historical && errors.Is(err, sql.ErrNoRows) {
			return retainFederationProject(ctx, tx, uid)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("%w: move project %s is not joined; join it and retry sync", ErrFederationIngestValidation, uid)
		}
		return id, err
	}
	from, err := lookup(payload.FromProjectUID)
	if err != nil {
		return 0, 0, err
	}
	to, err := lookup(payload.ToProjectUID)
	if err != nil {
		return 0, 0, err
	}
	if !historical && routeID != from && routeID != to {
		return 0, 0, fmt.Errorf("%w: move outside requested project", ErrFederationIngestValidation)
	}
	if !historical {
		if err := CheckFederatedIssueMove(ctx, tx, from, to); err != nil {
			return 0, 0, err
		}
	}
	return from, to, nil
}

// RemoteIssueEventProject keeps portable hashes and receipts tied to their
// envelope project. A trusted hub may deliver issue history through any later
// destination, including a page that precedes the move itself.
func RemoteIssueEventProject(ctx context.Context, tx *sql.Tx, route int64, e RemoteEvent) (int64, error) {
	var project int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE uid=$1`, e.ProjectUID).Scan(&project)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	missing := errors.Is(err, sql.ErrNoRows)
	if missing || e.Type == "issue.moved" || project != route {
		// Native pull trusts the joined hub with this stream's issue history.
		// A retained historical project identity needs no live credential or
		// binding after leave. Local authoring and hub push remain strict.
		var role string
		var enabled int
		var relay bool
		err := tx.QueryRowContext(ctx, `SELECT role,enabled,relay_config IS NOT NULL
 FROM federation_bindings WHERE project_id=$1`, route).Scan(&role, &enabled, &relay)
		if missing && (errors.Is(err, sql.ErrNoRows) || err == nil && (role != string(FederationRoleSpoke) || enabled != 1 || relay)) {
			return 0, fmt.Errorf("%w: event project is not joined", ErrFederationIngestValidation)
		}
		if err != nil {
			return 0, err
		}
		if role != string(FederationRoleSpoke) || enabled != 1 || relay {
			return 0, errors.Join(ErrFederatedReadOnly, ErrFederatedMoveUnsupported)
		}
	}
	if e.Type == "issue.moved" {
		_, destination, err := federationMoveProjects(ctx, tx, route, e, true)
		if err != nil {
			return 0, err
		}
		project, missing = destination, false
	}
	if missing || project != route {
		if EventIssueUID(e.IssueUID) == "" {
			return 0, fmt.Errorf("%w: project event outside requested stream", ErrFederationIngestValidation)
		}
	}
	if missing {
		if !katauid.Valid(e.ProjectUID) {
			return 0, fmt.Errorf("%w: invalid project UID", ErrFederationIngestValidation)
		}
		return retainFederationProject(ctx, tx, e.ProjectUID)
	}
	return project, nil
}

// retainFederationProject keeps the envelope's UID without reserving its hub name.
func retainFederationProject(ctx context.Context, tx *sql.Tx, uid string) (int64, error) {
	for suffix := 0; ; suffix++ {
		name := "federation-" + strings.ToLower(uid)
		if suffix > 0 {
			name = fmt.Sprintf("%s-%d", name, suffix)
		}
		var id int64
		err := tx.QueryRowContext(ctx, `INSERT INTO projects(uid,name,deleted_at) VALUES($1,$2,$3)
 ON CONFLICT DO NOTHING RETURNING id`, uid, name, time.Now().UTC().Format(EventTimestampFormat)).Scan(&id)
		if err == nil {
			if _, err = tx.ExecContext(ctx, `INSERT INTO project_access_policies(project_uid,visibility) VALUES($1,'teams')`, uid); err != nil {
				return 0, err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE meta SET value=CAST(CAST(value AS BIGINT)+1 AS TEXT) WHERE key='project_access_revision'`); err != nil {
				return 0, err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,'1') ON CONFLICT(key) DO NOTHING`, FederationRetainedProjectPrefix+uid)
			return id, err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		err = tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE uid=$1`, uid).Scan(&id)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
	}
}

// FederatedMoveDecision records the state used to decide whether to rehome an
// issue. It can be compared with a fresh decision before applying a snapshot.
type FederatedMoveDecision struct {
	IssueUID, SourceUID, SourceName, SourceShortID string
	IssueID, SourceID, TargetID                    int64
	RecurrenceID                                   sql.NullInt64
	Active, Joined, Exists                         bool
	// Snapshot reports that a destination snapshot, not a retained move,
	// relocates the issue.
	Snapshot bool
	// Park moves the issue into the retained placeholder for a destination
	// this spoke has not joined, so it leaves the joined source's lists.
	Park bool
}

// FederatedMoveIndex holds the events that can relocate each issue.
type FederatedMoveIndex struct {
	// Winners holds each issue's latest move or snapshot.
	Winners map[string]FoldEvent
	// Moves holds each issue's latest retained move.
	Moves map[string]FoldEvent
}

// IndexFederatedMoveEvents selects the latest move and the latest move or
// snapshot for each issue.
func IndexFederatedMoveEvents(events []FoldEvent) FederatedMoveIndex {
	index := FederatedMoveIndex{Winners: map[string]FoldEvent{}, Moves: map[string]FoldEvent{}}
	latest := func(into map[string]FoldEvent, e FoldEvent) {
		if previous, known := into[e.IssueUID]; !known || CompareClock(ClockOf(e), ClockOf(previous)) > 0 {
			into[e.IssueUID] = e
		}
	}
	for _, e := range events {
		switch e.Type {
		case "issue.moved":
			latest(index.Moves, e)
			latest(index.Winners, e)
		case "issue.snapshot":
			latest(index.Winners, e)
		}
	}
	return index
}

// PlanFederatedMovedIssues reads move decisions without changing any rows.
// ProjectID names the project being materialized; its own pull also plans the
// snapshot relocations described at planFederatedSnapshotRelocations.
func PlanFederatedMovedIssues(ctx context.Context, tx *sql.Tx, moves FederatedMoveIndex, p FoldProjection, projectID int64) ([]FederatedMoveDecision, []int64, error) {
	if err := dropPrivateIssues(ctx, tx, p, projectID); err != nil {
		return nil, nil, err
	}
	relocations, err := planFederatedSnapshotRelocations(ctx, tx, moves, p, projectID)
	if err != nil {
		return nil, nil, err
	}
	var decisions []FederatedMoveDecision
	projects := map[int64]bool{}
	for _, issue := range p.SortedIssues() {
		if decision, ok := relocations[issue.UID]; ok {
			decisions = append(decisions, decision)
			continue
		}
		if _, ok := moves.Moves[issue.UID]; !ok {
			continue
		}
		decision := FederatedMoveDecision{IssueUID: issue.UID}
		var placeholder bool
		if err := tx.QueryRowContext(ctx, `SELECT id,deleted_at IS NULL,EXISTS(SELECT 1 FROM meta WHERE key=$2) FROM projects WHERE uid=$1`, issue.ProjectUID, FederationRetainedProjectPrefix+issue.ProjectUID).Scan(&decision.TargetID, &decision.Active, &placeholder); err != nil {
			return nil, nil, err
		}
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1)`, decision.TargetID).Scan(&decision.Joined); err != nil {
			return nil, nil, err
		}
		var retained sql.NullString
		var unbound, active bool
		err := tx.QueryRowContext(ctx, `SELECT i.id,i.project_id,i.recurrence_id,p.uid,p.name,i.short_id,b.project_id IS NULL,p.deleted_at IS NULL,m.value FROM issues i JOIN projects p ON p.id=i.project_id LEFT JOIN federation_bindings b ON b.project_id=p.id LEFT JOIN meta m ON m.key='federation_retained_project.' || p.uid WHERE i.uid=$1`, issue.UID).Scan(&decision.IssueID, &decision.SourceID, &decision.RecurrenceID, &decision.SourceUID, &decision.SourceName, &decision.SourceShortID, &unbound, &active, &retained)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, err
		}
		decision.Exists = err == nil
		// An issue held in a standalone project keeps its local copy.
		standalone := unbound && (active || !retained.Valid)
		decision.Park = placeholder && !decision.Joined && decision.Exists && !standalone
		if decision.Joined && decision.Active {
			projects[decision.TargetID] = true
		}
		decisions = append(decisions, decision)
	}
	// When this fold places an issue in another project through that project's
	// own snapshot, which reaches this fold only through a recorded relocation,
	// refresh that project as an applied move would. History that arrives here
	// for the issue then reaches the project that holds it.
	relocatedTo := map[string]bool{}
	for uid, issue := range p.Issues {
		if snapshot, ok := moves.Winners[uid]; ok && snapshot.Type == "issue.snapshot" && snapshot.ProjectUID == issue.ProjectUID {
			relocatedTo[issue.ProjectUID] = true
		}
	}
	for _, uid := range slices.Sorted(maps.Keys(relocatedTo)) {
		var id int64
		var joined bool
		err := tx.QueryRowContext(ctx, `SELECT p.id,EXISTS(SELECT 1 FROM federation_bindings b WHERE b.project_id=p.id)
 FROM projects p WHERE p.uid=$1 AND p.deleted_at IS NULL`, uid).Scan(&id, &joined)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if joined && id != projectID {
			projects[id] = true
		}
	}
	return decisions, slices.Sorted(maps.Keys(projects)), nil
}

// planFederatedSnapshotRelocations finds issues that this project's own
// snapshot places here while another local project still holds their row. A
// spoke that joins after the hub moved an issue receives the destination's
// snapshot but never the move, so the snapshot relocates the held row the way
// an applied move would. Only the destination's own pull decides this, so a
// refused relocation fails that pull and no other. A pass that follows another
// project's moves into this one leaves such issues out of its reconciliation.
// Other projects see the relocation only after it is recorded.
func planFederatedSnapshotRelocations(ctx context.Context, tx *sql.Tx, moves FederatedMoveIndex, p FoldProjection, projectID int64) (map[string]FederatedMoveDecision, error) {
	var projectUID string
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT uid,deleted_at IS NULL FROM projects WHERE id=$1`, projectID).Scan(&projectUID, &active); err != nil {
		return nil, err
	}
	var uids []string
	for uid, issue := range p.Issues {
		snapshot, ok := moves.Winners[uid]
		if !ok || snapshot.Type != "issue.snapshot" || snapshot.ProjectUID != projectUID || issue.ProjectUID != projectUID {
			continue
		}
		// An issue with a retained move is rehomed by its move decision, as it
		// is without snapshots.
		if _, ok := moves.Moves[uid]; ok {
			continue
		}
		uids = append(uids, uid)
	}
	if len(uids) == 0 {
		return nil, nil
	}
	relocations := map[string]FederatedMoveDecision{}
	for chunk := range slices.Chunk(uids, 500) {
		slots, args := make([]string, len(chunk)), []any{projectID}
		for i, uid := range chunk {
			slots[i] = fmt.Sprintf("$%d", i+2)
			args = append(args, uid)
		}
		//nolint:gosec // G202: only generated placeholders enter SQL; all UIDs are bound.
		rows, err := tx.QueryContext(ctx, `SELECT i.uid,i.id,i.project_id,i.recurrence_id,p.uid,p.name,i.short_id
 FROM issues i JOIN projects p ON p.id=i.project_id
 WHERE i.project_id<>$1 AND i.uid IN (`+strings.Join(slots, ",")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			decision := FederatedMoveDecision{TargetID: projectID, Active: active, Joined: true, Exists: true, Snapshot: true}
			if err := rows.Scan(&decision.IssueUID, &decision.IssueID, &decision.SourceID, &decision.RecurrenceID, &decision.SourceUID, &decision.SourceName, &decision.SourceShortID); err != nil {
				_ = rows.Close()
				return nil, err
			}
			relocations[decision.IssueUID] = decision
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}
	if FollowingMovedProjects(ctx) {
		for uid := range relocations {
			delete(p.Issues, uid)
		}
		return nil, nil
	}
	origin, err := federationNativeHubOrigin(ctx, tx, projectID)
	if err != nil {
		return nil, err
	}
	for _, decision := range relocations {
		// Only another replica of the same hub can hand its issue over.
		source, err := federationNativeHubOrigin(ctx, tx, decision.SourceID)
		if err != nil {
			return nil, err
		}
		if origin == "" || source != origin {
			return nil, fmt.Errorf("%w: issue %s is held in project %s, and the two projects are not both joined directly to the same hub", errors.Join(ErrFederatedReadOnly, ErrFederatedMoveUnsupported), decision.IssueUID, decision.SourceName)
		}
	}
	return relocations, nil
}

// federationNativeHubOrigin returns the hub origin of a project's direct spoke
// binding, or "" when the project has none.
func federationNativeHubOrigin(ctx context.Context, tx *sql.Tx, projectID int64) (string, error) {
	var hubURL string
	err := tx.QueryRowContext(ctx, `SELECT hub_url FROM federation_bindings
 WHERE project_id=$1 AND role='spoke' AND relay_config IS NULL`, projectID).Scan(&hubURL)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	origin, err := httpurl.CanonicalHTTPOrigin(hubURL)
	if err != nil {
		return "", nil
	}
	return origin, nil
}

// AppendFederatedRelocationHistory adds the holding project's events for each
// issue a snapshot relocates. Until the relocation is recorded, the
// destination's fold has only the hub snapshot, and reconciling from it alone
// would drop the issue's spoke-local discussion. It reports whether any history
// was added, in which case the caller folds and plans once more.
func AppendFederatedRelocationHistory(events []FoldEvent, decisions []FederatedMoveDecision, sourceEvents func(sourceID int64, issueUIDs []string) ([]FoldEvent, error)) ([]FoldEvent, bool, error) {
	relocated := map[int64]map[string]bool{}
	for _, decision := range decisions {
		if decision.Snapshot && decision.Exists && decision.SourceID != decision.TargetID {
			if relocated[decision.SourceID] == nil {
				relocated[decision.SourceID] = map[string]bool{}
			}
			relocated[decision.SourceID][decision.IssueUID] = true
		}
	}
	if len(relocated) == 0 {
		return events, false, nil
	}
	seen := make(map[string]bool, len(events))
	for _, event := range events {
		seen[event.UID] = true
	}
	added := false
	for _, sourceID := range slices.Sorted(maps.Keys(relocated)) {
		history, err := sourceEvents(sourceID, slices.Sorted(maps.Keys(relocated[sourceID])))
		if err != nil {
			return nil, false, err
		}
		for _, event := range history {
			if relocated[sourceID][event.IssueUID] && !seen[event.UID] {
				seen[event.UID] = true
				events = append(events, event)
				added = true
			}
		}
	}
	return events, added, nil
}

// RehomeFederatedMovedIssues preserves local row identities and connector/claim
// state before the existing per-project reconciliation writes the folded view.
func RehomeFederatedMovedIssues(ctx context.Context, tx *sql.Tx, moves FederatedMoveIndex, p FoldProjection, decisions []FederatedMoveDecision, assign func(int64, FoldIssue) (string, error), validate func(int64, int64, int64) error, afterRehome func(string, string) error, applyUnjoined func(int64, FoldIssue, FoldProjection) error, acceptedEventUIDs []string, insertResetControl func(Project, *FederationMovedReference) (int64, error)) error {
	for _, decision := range decisions {
		issue := p.Issues[decision.IssueUID]
		winner := moves.Winners[issue.UID]
		if winner.Type == "issue.snapshot" && !decision.Snapshot {
			winner = moves.Moves[issue.UID]
		}
		target, active := decision.TargetID, decision.Active
		// A detached destination retains standalone data. Its former streams
		// may keep syncing, but cannot reconcile that destination's projection.
		if !decision.Joined {
			delete(p.Issues, issue.UID)
			if !decision.Park {
				continue
			}
		}
		id, source := decision.IssueID, decision.SourceID
		sourceProject := Project{UID: decision.SourceUID, Name: decision.SourceName}
		sourceShort := decision.SourceShortID
		if !decision.Exists {
			if active {
				// A cold replica can expose an empty projection at the append
				// cursor before this fold creates the destination issue row.
				if winner.Type != "issue.moved" {
					continue
				}
				from, _ := StringValue(PayloadMap(winner.Payload)["from_project_uid"])
				if err := tx.QueryRowContext(ctx, `SELECT id,uid,name FROM projects WHERE uid=$1`, from).Scan(&sourceProject.ID, &sourceProject.UID, &sourceProject.Name); err != nil {
					return err
				}
				if err := recordFederationMoveDisplacement(ctx, tx, sourceProject, issue.ProjectUID, winner, acceptedEventUIDs, nil, insertResetControl); err != nil {
					return err
				}
			} else {
				delete(p.Issues, issue.UID)
			}
			continue
		}
		if source == target {
			if decision.Park && !active {
				if err := applyUnjoined(target, issue, p); err != nil {
					return err
				}
			}
			continue
		}
		if !decision.Park && !active {
			return ErrNotFound
		}
		// Move ingress has already checked its authority and endpoints. Replaying
		// trusted history must also work after a former source has left.
		if decision.RecurrenceID.Valid {
			return fmt.Errorf("%w: %w", ErrFederationIngestValidation, &RecurrencePinnedError{})
		}
		if err := validate(id, source, target); err != nil {
			return fmt.Errorf("%w: %w", ErrFederationIngestValidation, err)
		}

		short, err := assign(target, issue)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE issues SET project_id=$1,short_id=$2,revision=revision+1 WHERE id=$3`, target, short, id); err != nil {
			return err
		}
		if err := afterRehome(issue.UID, issue.ProjectUID); err != nil {
			return err
		}
		sourceProject.ID = source
		payload := PayloadMap(winner.Payload)
		fromProject, _ := StringValue(payload["from_project_uid"])
		fromShort, _ := StringValue(payload["from_short_id"])
		var reference *FederationMovedReference
		if winner.Type == "issue.snapshot" || sourceProject.UID != fromProject || sourceShort != fromShort {
			reference = &FederationMovedReference{IssueUID: issue.UID, FromProjectUID: sourceProject.UID, FromShortID: sourceShort, MoveEventUID: winner.UID}
		}
		if err := recordFederationMoveDisplacement(ctx, tx, sourceProject, issue.ProjectUID, winner, acceptedEventUIDs, reference, insertResetControl); err != nil {
			return err
		}
		for _, query := range []string{
			`UPDATE issue_claims SET project_id=$1 WHERE issue_id=$2`,
			`UPDATE pending_claim_requests SET project_id=$1 WHERE issue_id=$2`,
			`UPDATE import_mappings SET project_id=$1,observed_status=NULL,observed_status_at=NULL,pending_event_uid=NULL,remote_locator=NULL WHERE issue_id=$2`,
			`UPDATE external_root_bindings SET project_id=$1 WHERE issue_id=$2`,
		} {
			if _, err := tx.ExecContext(ctx, query, target, id); err != nil {
				return err
			}
		}
		if decision.Park {
			// Like any issue outside the joined projects, a parked issue keeps
			// no links. Joining its project restores them from history.
			if _, err := tx.ExecContext(ctx, `DELETE FROM links WHERE from_issue_id=$1 OR to_issue_id=$1`, id); err != nil {
				return err
			}
			if err := applyUnjoined(target, issue, p); err != nil {
				return err
			}
		}
	}
	return nil
}

type movedProjectPassKey struct{}

// FollowingMovedProjects reports whether a destination reconciliation pass is running.
func FollowingMovedProjects(ctx context.Context) bool {
	v, _ := ctx.Value(movedProjectPassKey{}).(bool)
	return v
}

// WithMovedProjectPass prevents destination reconciliation from recursively following moves.
func WithMovedProjectPass(ctx context.Context) context.Context {
	return context.WithValue(ctx, movedProjectPassKey{}, true)
}

// RestrictFoldProject gives the existing reconcilers only their own issue view.
func RestrictFoldProject(p *FoldProjection, projectUID string) {
	RestrictFoldProjectWhere(p, projectUID, nil)
}

// RestrictFoldProjectWhere applies an additional issue filter to a project view.
func RestrictFoldProjectWhere(p *FoldProjection, projectUID string, keep func(string) bool) {
	for uid, issue := range p.Issues {
		if issue.ProjectUID != projectUID || (keep != nil && !keep(uid)) {
			delete(p.Issues, uid)
		}
	}
	for uid, comment := range p.Comments {
		if _, ok := p.Issues[comment.IssueUID]; !ok {
			delete(p.Comments, uid)
		}
	}
	for key := range p.Labels {
		if _, ok := p.Issues[key.IssueUID]; !ok {
			delete(p.Labels, key)
		}
	}
}

// ClearFederatedMovedIssueHistory removes every contributing stream for issues
// being reset. Keeping a former source baseline would recreate a purged issue.
func ClearFederatedMovedIssueHistory(ctx context.Context, tx *sql.Tx, projectID int64, originInstanceUID string, postgres bool) error {
	// Only quarantines covering subject events being removed block this reset;
	// unrelated quarantined work in a contributing stream remains independent.
	rows, err := tx.QueryContext(ctx, `SELECT q.event_uids FROM federation_quarantine q
 WHERE q.project_id<>$1 AND q.direction='push' AND q.skipped_at IS NULL
 AND EXISTS(SELECT 1 FROM events e WHERE e.project_id=q.project_id
 AND e.issue_uid IN (SELECT uid FROM issues WHERE project_id=$1))`, projectID)
	if err != nil {
		return err
	}
	quarantineUIDs := map[string]bool{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			_ = rows.Close()
			return err
		}
		var uids []string
		if err := json.Unmarshal([]byte(raw), &uids); err != nil {
			_ = rows.Close()
			return err
		}
		for _, uid := range uids {
			quarantineUIDs[uid] = true
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	if len(quarantineUIDs) > 0 {
		args := []any{projectID}
		placeholders := make([]string, 0, len(quarantineUIDs))
		for uid := range quarantineUIDs {
			args = append(args, uid)
			placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)))
		}
		var quarantined bool
		//nolint:gosec // Only generated placeholders are joined; all UIDs are bound.
		query := `SELECT EXISTS(SELECT 1 FROM events e WHERE e.project_id<>$1
  AND e.issue_uid IN (SELECT uid FROM issues WHERE project_id=$1)
  AND e.uid IN (` + strings.Join(placeholders, ",") + `))`
		if err := tx.QueryRowContext(ctx, query, args...).Scan(&quarantined); err != nil {
			return err
		}
		if quarantined {
			return ErrFederationResetBlockedByQuarantine
		}
	}
	// A destination reset must not discard offline work awaiting its former
	// source stream's acknowledgement, even when the destination is read-only.
	// Leaving retires a source binding and its cursor; its retained acknowledged
	// history must not become pending again against an invented zero cursor.
	var pending bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e
 JOIN federation_bindings b ON b.project_id=e.project_id
 WHERE e.project_id<>$1 AND e.origin_instance_uid=$2
 AND e.issue_uid IN (SELECT uid FROM issues WHERE project_id=$1)
 AND e.id>b.push_cursor_event_id
 AND NOT (`+FederationHeldEventSQL("e")+`)
 AND `+FederationUnresolvedEventSQL("e")+`)`, projectID, originInstanceUID).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return ErrFederationResetBlockedByPendingPush
	}
	if err := PreserveFederationProjectIdentityDependencies(ctx, tx, projectID); err != nil {
		return fmt.Errorf("preserve former project identity dependencies: %w", err)
	}
	if err := pruneSkippedEventsForReset(ctx, tx, projectID); err != nil {
		return fmt.Errorf("prune skipped events for reset: %w", err)
	}
	// Keep this spoke's rejoin local-only events, retained skipped events in
	// this project, and unresolved held/pending edits. Skipped events from
	// former projects belong to moved tasks and are removed here.
	//nolint:gosec // Only the fixed snapshot type list is joined; values are bound.
	_, err = tx.ExecContext(ctx, `DELETE FROM events AS e WHERE e.issue_uid IN (SELECT uid FROM issues WHERE project_id=$1)
 AND NOT (`+federationKeptLocalSQL("e")+`)
 AND NOT (e.project_id=$1 AND `+federationSkippedDispositionSQL("e")+`)
 AND NOT `+federationHeldCreationSQL("e")+`
 AND NOT (e.origin_instance_uid=$2 AND e.type NOT IN ('issue.created','issue.moved',`+FederationSnapshotEventTypesSQL()+`) AND (`+FederationHeldEventSQL("e")+` OR (`+FederationUnresolvedEventSQL("e")+` AND EXISTS (SELECT 1 FROM federation_bindings b WHERE b.project_id=e.project_id AND e.id>b.push_cursor_event_id) AND `+FederationEventReferencesMovedIssueSQL("e", postgres)+`)))`, projectID, originInstanceUID)
	return err
}

// FederationHeldEventSQL selects unresolved local edits beyond a departed
// source's cursor. Excluding accepted events prevents an edit accepted out of
// order from hiding newer hub values after a reset.
func FederationHeldEventSQL(alias string) string {
	return alias + `.type NOT IN ('issue.created','issue.moved',` + FederationSnapshotEventTypesSQL() + `)
 AND ` + FederationUnresolvedEventSQL(alias) + `
 AND ` + federationAfterHeldCursorSQL(alias)
}

// ClearFederatedProjectEvents retains source envelopes still contributing to
// issues now owned elsewhere. A source reset cannot rewind those destinations.
// The hub's history of a private issue has no such destination: the new
// baseline brings it again, unless the hub purged the issue.
func ClearFederatedProjectEvents(ctx context.Context, tx *sql.Tx, projectID int64, originInstanceUID string, postgres bool) error {
	//nolint:gosec // G202: SQL fragments use fixed aliases; values are bound.
	if _, err := tx.ExecContext(ctx, `DELETE FROM events AS e WHERE e.project_id=$1
	 AND NOT (`+federationUnsharedDispositionSQL("e")+`) AND NOT `+federationHeldCreationSQL("e")+`
	 AND (`+privateEventIssueSQL("e")+` OR NOT (`+FederationEventReferencesMovedIssueSQL("e", postgres)+`))
 AND NOT (e.origin_instance_uid=$2 AND `+FederationHeldEventSQL("e")+`)`, projectID, originInstanceUID); err != nil {
		return err
	}
	if err := clearDroppedSkippedCommentGuards(ctx, tx, projectID); err != nil {
		return err
	}
	return DetachProjectIssueEvents(ctx, tx, projectID)
}

// ClearReplacedIssueMoves removes moves that other projects recorded for the
// issues of a project whose history a relay checkpoint replaces. Without the
// move back, which that history held, an older move out would win.
func ClearReplacedIssueMoves(ctx context.Context, tx *sql.Tx, projectID int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM events WHERE type='issue.moved' AND project_id<>$1
 AND issue_uid IN (SELECT uid FROM issues WHERE project_id=$1)`, projectID)
	return err
}

// DetachProjectIssueEvents lets a reset delete a project's issue rows.
// Retained envelopes may still refer numerically to a peer being reset.
// Portable UIDs and content hashes remain intact when local FKs detach.
func DetachProjectIssueEvents(ctx context.Context, tx *sql.Tx, projectID int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE events SET issue_id=NULL
 WHERE issue_id IN (SELECT id FROM issues WHERE project_id=$1)`, projectID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE events SET related_issue_id=NULL
 WHERE related_issue_id IN (SELECT id FROM issues WHERE project_id=$1)`, projectID)
	return err
}
