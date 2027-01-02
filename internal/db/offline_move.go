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
)

// OfflineMovePrefix marks a task that moved into a disconnected shared project.
// The key is federation_offline_move.<project_uid>.<issue_uid>; the value is
// the source project UID (or empty when unknown). While the marker exists, the
// destination project refuses to reconnect until the task moves back out.
const OfflineMovePrefix = "federation_offline_move."

// OfflineMoveMetaKey returns the meta key marking issueUID as offline-moved
// into projectUID.
func OfflineMoveMetaKey(projectUID, issueUID string) string {
	return OfflineMovePrefix + projectUID + "." + issueUID
}

func offlineMoveProjectPrefix(projectUID string) string {
	return OfflineMovePrefix + projectUID + "."
}

// OfflineMoveDeparture describes an offline-moved issue leaving a disconnected
// shared project so move cleanup can retire its local events without turning
// the temporary project into a private-issue home.
type OfflineMoveDeparture struct {
	FromID        int64
	FromUID       string
	OriginHomeUID string
	LegacyMoveID  int64
}

func isDisconnectedSharedProject(ctx context.Context, tx *sql.Tx, projectID int64) (string, string, bool, error) {
	var uid, name string
	if err := tx.QueryRowContext(ctx, `SELECT uid, name FROM projects WHERE id=$1`, projectID).Scan(&uid, &name); err != nil {
		return "", "", false, err
	}
	prefix := offlineMoveProjectPrefix(uid)
	var disconnected bool
	err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1)
 AND (EXISTS(SELECT 1 FROM meta WHERE key=$2) OR EXISTS(SELECT 1 FROM meta WHERE substr(key,1,length($3))=$3))`,
		projectID, FederationHeldCursorPrefix+uid, prefix).Scan(&disconnected)
	return uid, name, disconnected, err
}

func heldCursorForProject(ctx context.Context, tx *sql.Tx, projectUID string) (int64, error) {
	var held int64
	err := tx.QueryRowContext(ctx, `SELECT CAST(value AS BIGINT) FROM meta WHERE key=$1`, FederationHeldCursorPrefix+projectUID).Scan(&held)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return held, err
}

func localOrFormerOriginSQL(alias, originParam string) string {
	return `(` + alias + `.origin_instance_uid=` + originParam + ` OR EXISTS(SELECT 1 FROM meta former WHERE former.key='` + FormerInstanceUIDMetaPrefix + `' || ` + alias + `.origin_instance_uid))`
}

func lookupVisibleProjectName(ctx context.Context, tx *sql.Tx, projectUID string) (string, error) {
	if projectUID == "" || !ProjectAttributionVisible(ctx, projectUID) {
		return "", nil
	}
	var name string
	err := tx.QueryRowContext(ctx, `SELECT name FROM projects WHERE uid=$1 AND deleted_at IS NULL`, projectUID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

// OfflineMoveWarningsForMove returns user-facing warnings when a move puts one
// or more tasks into a disconnected shared project (excluding genuine returns
// to a private issue's own shared home).
func OfflineMoveWarningsForMove(ctx context.Context, tx *sql.Tx, toID int64, items []IssueMoveTreeItem) ([]string, error) {
	toUID, toName, disconnected, err := isDisconnectedSharedProject(ctx, tx, toID)
	if err != nil || !disconnected {
		return nil, err
	}
	count := 0
	for _, item := range items {
		var issueUID string
		if err := tx.QueryRowContext(ctx, `SELECT uid FROM issues WHERE id=$1`, item.In.IssueID).Scan(&issueUID); err != nil {
			return nil, err
		}
		mark, err := loadPrivateMark(ctx, tx, issueUID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil && mark.home == toUID {
			continue
		}
		count++
	}
	if count == 0 {
		return nil, nil
	}
	if count == 1 {
		return []string{fmt.Sprintf("this task stays on this computer; %s cannot reconnect until you move it back. To share it, create a new task after reconnecting.", toName)}, nil
	}
	return []string{fmt.Sprintf("these %d tasks stay on this computer; %s cannot reconnect until you move them back. To share them, create new tasks after reconnecting.", count, toName)}, nil
}

// PrepareOfflineMoveDepartures inspects issues about to finish moving so
// ApplyPrivateIssueMoves skips creating a private-issue home for a project
// that only held the issue via an offline move.
func PrepareOfflineMoveDepartures(ctx context.Context, tx *sql.Tx, origin string, moves []Event) (map[string]OfflineMoveDeparture, error) {
	departures := map[string]OfflineMoveDeparture{}
	for _, move := range moves {
		issueUID := EventIssueUID(move.IssueUID)
		fromUID, _ := StringValue(PayloadMap(jsontext.Value(move.Payload))["from_project_uid"])
		if issueUID == "" || fromUID == "" {
			continue
		}
		var fromID int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE uid=$1`, fromUID).Scan(&fromID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, err
		}
		var originHome string
		err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, OfflineMoveMetaKey(fromUID, issueUID)).Scan(&originHome)
		if err == nil {
			departures[issueUID] = OfflineMoveDeparture{FromID: fromID, FromUID: fromUID, OriginHomeUID: originHome}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		legacy, found, err := findLegacyOfflineMoveForIssue(ctx, tx, fromID, fromUID, issueUID, origin)
		if err != nil {
			return nil, err
		}
		if found {
			departures[issueUID] = OfflineMoveDeparture{
				FromID:        fromID,
				FromUID:       fromUID,
				OriginHomeUID: legacy.fromUID,
				LegacyMoveID:  legacy.id,
			}
		}
	}
	return departures, nil
}

// ApplyOfflineMoves retires offline-move markers and events on departure and
// records durable markers when issues move into a disconnected shared project.
func ApplyOfflineMoves(ctx context.Context, tx *sql.Tx, origin string, toID int64, moves []Event, departures map[string]OfflineMoveDeparture) error {
	for issueUID, dep := range departures {
		held, err := heldCursorForProject(ctx, tx, dep.FromUID)
		if err != nil {
			return err
		}
		minEventID := held
		if dep.LegacyMoveID > 0 {
			minEventID = max(minEventID, dep.LegacyMoveID-1)
		} else {
			var arrivalID int64
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM events WHERE project_id=$1 AND issue_uid=$2 AND type='issue.moved'`,
				dep.FromID, issueUID).Scan(&arrivalID); err != nil {
				return err
			}
			if arrivalID > 0 {
				minEventID = max(minEventID, arrivalID-1)
			}
		}
		// Keep all unpublished events from this temporary visit local so the
		// project can reconnect cleanly without sending unknown-issue events.
		//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value)
 SELECT '`+FederationAcknowledgedEventPrefix+`' || $1 || '.' || e.uid,'`+federationPrivateMark+`'
 FROM events e
 WHERE e.project_id=$2 AND e.issue_uid=$3 AND e.id>$4 AND `+localOrFormerOriginSQL("e", "$5")+`
 ON CONFLICT(key) DO NOTHING`,
			dep.FromUID, dep.FromID, issueUID, minEventID, origin); err != nil {
			return fmt.Errorf("keep departed offline move local: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, OfflineMoveMetaKey(dep.FromUID, issueUID)); err != nil {
			return fmt.Errorf("clear offline move marker: %w", err)
		}
	}

	toUID, _, disconnected, err := isDisconnectedSharedProject(ctx, tx, toID)
	if err != nil || !disconnected {
		return err
	}
	for _, move := range moves {
		issueUID := EventIssueUID(move.IssueUID)
		if issueUID == "" {
			continue
		}
		var genuineReturn bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE key=$1 AND value=$2)`,
			FederationAcknowledgedEventPrefix+toUID+"."+move.UID, federationPrivateMark).Scan(&genuineReturn); err != nil {
			return err
		}
		if genuineReturn {
			continue
		}
		fromUID, _ := StringValue(PayloadMap(jsontext.Value(move.Payload))["from_project_uid"])
		originHome := fromUID
		if dep, ok := departures[issueUID]; ok && dep.OriginHomeUID != "" {
			originHome = dep.OriginHomeUID
		} else if mark, err := loadPrivateMark(ctx, tx, issueUID); err == nil && mark.home != "" {
			originHome = mark.home
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			OfflineMoveMetaKey(toUID, issueUID), originHome); err != nil {
			return fmt.Errorf("mark offline move: %w", err)
		}
	}
	return nil
}

type legacyMoveCandidate struct {
	id       int64
	uid      string
	issueUID string
	shortID  string
	title    string
	fromUID  string
	payload  string
	clock    EventHLCTimestamp
}

func findLegacyOfflineMoveForIssue(ctx context.Context, tx *sql.Tx, projectID int64, projectUID, issueUID, origin string) (legacyMoveCandidate, bool, error) {
	held, err := heldCursorForProject(ctx, tx, projectUID)
	if err != nil {
		return legacyMoveCandidate{}, false, err
	}
	candidates, err := scanLegacyOfflineMoves(ctx, tx, projectID, held, origin, issueUID)
	if err != nil {
		return legacyMoveCandidate{}, false, err
	}
	for _, cand := range candidates {
		proven, _, err := isProvenLegacyReturn(ctx, tx, projectID, projectUID, cand)
		if err != nil {
			return legacyMoveCandidate{}, false, err
		}
		if !proven {
			return cand, true, nil
		}
	}
	return legacyMoveCandidate{}, false, nil
}

func scanLegacyOfflineMoves(ctx context.Context, tx *sql.Tx, projectID, cursor int64, origin, filterIssueUID string) ([]legacyMoveCandidate, error) {
	issueFilter := ""
	args := []any{projectID, cursor, origin}
	if filterIssueUID != "" {
		issueFilter = " AND e.issue_uid=$4"
		args = append(args, filterIssueUID)
	}
	// Exclude snapshotless local moves that were already superseded by a later
	// hub snapshot or remote-origin event in the same project (e.g. a local move
	// from before the project first joined federation).
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT e.id, e.uid, e.issue_uid, i.short_id, i.title, e.payload, e.hlc_physical_ms, e.hlc_counter
 FROM events e
 JOIN issues i ON i.uid=e.issue_uid AND i.project_id=$1
 WHERE e.project_id=$1 AND e.type='issue.moved' AND e.id>$2`+issueFilter+`
   AND `+localOrFormerOriginSQL("e", "$3")+`
   AND NOT EXISTS(SELECT 1 FROM meta a WHERE a.key='`+FederationAcknowledgedEventPrefix+`' || (SELECT uid FROM projects WHERE id=$1) || '.' || e.uid)
   AND NOT EXISTS(SELECT 1 FROM events later WHERE later.project_id=$1 AND later.issue_uid=e.issue_uid AND later.id>e.id
     AND (later.type IN (`+FederationSnapshotEventTypesSQL()+`) OR NOT `+localOrFormerOriginSQL("later", "$3")+`))
 ORDER BY e.id DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("scan legacy offline moves: %w", err)
	}
	defer func() { _ = rows.Close() }()
	seen := map[string]bool{}
	var out []legacyMoveCandidate
	for rows.Next() {
		var cand legacyMoveCandidate
		if err := rows.Scan(&cand.id, &cand.uid, &cand.issueUID, &cand.shortID, &cand.title, &cand.payload, &cand.clock.PhysicalMS, &cand.clock.Counter); err != nil {
			return nil, err
		}
		if seen[cand.issueUID] {
			continue
		}
		seen[cand.issueUID] = true
		if !isLocalMove(cand.payload) {
			continue
		}
		cand.fromUID, _ = StringValue(PayloadMap(jsontext.Value(cand.payload))["from_project_uid"])
		out = append(out, cand)
	}
	return out, rows.Err()
}

// isProvenLegacyReturn reports whether cand (an unmarked snapshotless
// issue.moved into projectID) has positive proof in this database of being a
// genuine return from a local-only departure out of projectID with no hub move
// in between. Whenever proof is incomplete, it returns false so the task stays
// local and is never sent to the hub.
func isProvenLegacyReturn(ctx context.Context, tx *sql.Tx, projectID int64, projectUID string, cand legacyMoveCandidate) (bool, EventHLCTimestamp, error) {
	mark, err := loadPrivateMark(ctx, tx, cand.issueUID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, EventHLCTimestamp{}, err
	}
	if err == nil && mark.home != projectUID {
		return false, EventHLCTimestamp{}, nil
	}
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT e.id, e.payload, e.hlc_physical_ms, e.hlc_counter
 FROM events e
 WHERE e.issue_uid=$1 AND e.type='issue.moved' AND e.id<$2 AND NOT `+FederationPrivateEventSQL("e")+`
 ORDER BY e.id DESC`, cand.issueUID, cand.id)
	if err != nil {
		return false, EventHLCTimestamp{}, fmt.Errorf("check legacy return history: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var depID int64
	var depClock EventHLCTimestamp
	foundDeparture := false
	for rows.Next() {
		var id int64
		var payload string
		var clock EventHLCTimestamp
		if err := rows.Scan(&id, &payload, &clock.PhysicalMS, &clock.Counter); err != nil {
			return false, EventHLCTimestamp{}, err
		}
		if !isLocalMove(payload) {
			return false, EventHLCTimestamp{}, nil
		}
		fromUID, _ := StringValue(PayloadMap(jsontext.Value(payload))["from_project_uid"])
		if fromUID == projectUID {
			depID = id
			depClock = clock
			foundDeparture = true
			break
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || !foundDeparture {
		return false, EventHLCTimestamp{}, err
	}
	var introducedBefore bool
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e
 WHERE e.project_id=$1 AND e.issue_uid=$2 AND e.id<$3
   AND (e.type IN ('issue.created',`+FederationSnapshotEventTypesSQL()+`) OR (e.type='issue.moved' AND NOT `+FederationPrivateEventSQL("e")+`)))`,
		projectID, cand.issueUID, depID).Scan(&introducedBefore); err != nil {
		return false, EventHLCTimestamp{}, err
	}
	return introducedBefore, depClock, nil
}

// recoverLegacyReturn marks a proven pre-mark return move as private and
// carries/adopts all unpublished local and former-instance events of the
// returned issue (both pre-return edits in other projects and post-return edits
// in projectID) under writer.Origin in chronological order with HLCs intact.
func recoverLegacyReturn(ctx context.Context, tx *sql.Tx, writer PrivateIssueWriter, projectID int64, projectUID, projectName string, cursor int64, cand legacyMoveCandidate, depClock EventHLCTimestamp) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO NOTHING`,
		FederationAcknowledgedEventPrefix+projectUID+"."+cand.uid, federationPrivateMark); err != nil {
		return fmt.Errorf("mark legacy return move private: %w", err)
	}
	if err := DeletePrivateIssueMark(ctx, tx, cand.issueUID); err != nil {
		return err
	}
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT e.id, e.uid, e.project_id, e.origin_instance_uid
 FROM events e
 WHERE e.issue_uid=$1 AND e.type<>'issue.moved' AND e.type IN (`+FederationPushEventTypesSQL()+`)
   AND e.id>$2 AND `+localOrFormerOriginSQL("e", "$3")+`
   AND (e.hlc_physical_ms>$4 OR (e.hlc_physical_ms=$4 AND e.hlc_counter>=$5))
   AND `+FederationUnresolvedEventSQL("e")+`
 ORDER BY e.id ASC`, cand.issueUID, cursor, writer.Origin, depClock.PhysicalMS, depClock.Counter)
	if err != nil {
		return fmt.Errorf("list legacy return events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	type recoveredEvent struct {
		id        int64
		uid       string
		projectID int64
		origin    string
	}
	var events []recoveredEvent
	for rows.Next() {
		var ev recoveredEvent
		if err := rows.Scan(&ev.id, &ev.uid, &ev.projectID, &ev.origin); err != nil {
			return err
		}
		events = append(events, ev)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(events) == 0 {
		return err
	}
	var rehashIDs []int64
	for _, ev := range events {
		if ev.projectID == projectID && ev.origin == writer.Origin {
			continue
		}
		if ev.projectID != projectID {
			if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1 || (SELECT uid FROM projects WHERE id=$2) || $3`,
				FederationAcknowledgedEventPrefix, ev.projectID, "."+ev.uid); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE events SET project_id=$1, project_name=$2, origin_instance_uid=$3 WHERE id=$4`,
			projectID, projectName, writer.Origin, ev.id); err != nil {
			return fmt.Errorf("adopt legacy return event: %w", err)
		}
		rehashIDs = append(rehashIDs, ev.id)
	}
	if len(rehashIDs) == 0 {
		return nil
	}
	return writer.Rehash(rehashIDs)
}

// CheckOfflineMovesTx checks projectID for durable offline-move markers and
// (when rejoin or connected) unproven pre-marker offline moves. When mutate is
// true it also cleans orphaned markers, recovers proven pre-marker returns,
// and purges undeliverable relay outbox entries for blocking offline moves on
// already-connected bridges so the operator can disconnect cleanly.
func CheckOfflineMovesTx(ctx context.Context, tx *sql.Tx, projectID int64, writer PrivateIssueWriter, rejoin, connected, mutate bool) error {
	var projectUID, projectName string
	if err := tx.QueryRowContext(ctx, `SELECT uid, name FROM projects WHERE id=$1`, projectID).Scan(&projectUID, &projectName); err != nil {
		return err
	}
	prefix := offlineMoveProjectPrefix(projectUID)
	if mutate {
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE substr(key,1,length($1))=$1
 AND NOT EXISTS(SELECT 1 FROM issues i WHERE i.project_id=$2 AND i.uid=substr(meta.key,$3))`,
			prefix, projectID, len(prefix)+1); err != nil {
			return fmt.Errorf("prune stale offline move markers: %w", err)
		}
	}
	refusal := &PrivateIssuesError{OfflineMove: true, Connected: connected, ProjectName: projectName}
	seen := map[string]bool{}
	var blockingUIDs []string
	addHome := func(homeUID string) error {
		name, err := lookupVisibleProjectName(ctx, tx, homeUID)
		if err != nil {
			return err
		}
		if name != "" && !slices.Contains(refusal.Homes, name) {
			refusal.Homes = append(refusal.Homes, name)
		}
		return nil
	}

	// 1. Durable offline-move markers (never depend on push cursors or move history).
	rows, err := tx.QueryContext(ctx, `SELECT i.uid, i.short_id, i.title, m.value
 FROM issues i
 JOIN meta m ON m.key=$2 || i.uid
 WHERE i.project_id=$1
 ORDER BY i.id`, projectID, prefix)
	if err != nil {
		return fmt.Errorf("list offline move markers: %w", err)
	}
	type markedRow struct {
		issue   LocallyMovedIssue
		homeUID string
	}
	var marked []markedRow
	for rows.Next() {
		var row markedRow
		row.issue.ProjectName = projectName
		if err := rows.Scan(&row.issue.UID, &row.issue.ShortID, &row.issue.Title, &row.homeUID); err != nil {
			_ = rows.Close()
			return err
		}
		marked = append(marked, row)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, row := range marked {
		seen[row.issue.UID] = true
		blockingUIDs = append(blockingUIDs, row.issue.UID)
		refusal.Count++
		refusal.Issues = append(refusal.Issues, row.issue)
		if err := addHome(row.homeUID); err != nil {
			return err
		}
	}

	// 2. One narrow scan for moves made before durable markers existed.
	if rejoin || connected {
		cursor, err := offlineMoveScanCursor(ctx, tx, projectID, projectUID, connected)
		if err != nil {
			return err
		}
		origin := writer.Origin
		if origin == "" {
			if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='instance_uid'`).Scan(&origin); err != nil {
				return err
			}
		}
		candidates, err := scanLegacyOfflineMoves(ctx, tx, projectID, cursor, origin, "")
		if err != nil {
			return err
		}
		var hadFederationHistory bool
		if connected {
			hadFederationHistory = true
		} else if len(candidates) > 0 {
			hadFederationHistory, err = projectHadFederationHistory(ctx, tx, projectID, projectUID, origin)
			if err != nil {
				return err
			}
		}
		for _, cand := range candidates {
			if seen[cand.issueUID] {
				continue
			}
			// A brand-new local project with no prior federation history can
			// carry ordinary local moves from another never-federated project
			// into its first federation join. Keep refusing when the source
			// project is missing, had federation history, or the issue already
			// had earlier events here.
			if !hadFederationHistory && cand.fromUID != "" {
				var sourceID int64
				err := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE uid=$1 AND deleted_at IS NULL`, cand.fromUID).Scan(&sourceID)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if err == nil {
					sourceFed, err := projectHadFederationHistory(ctx, tx, sourceID, cand.fromUID, origin)
					if err != nil {
						return err
					}
					var earlierHere bool
					if !sourceFed {
						if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE project_id=$1 AND issue_uid=$2 AND id<$3)`, projectID, cand.issueUID, cand.id).Scan(&earlierHere); err != nil {
							return err
						}
					}
					if !sourceFed && !earlierHere {
						continue
					}
				}
			}
			proven, depClock, err := isProvenLegacyReturn(ctx, tx, projectID, projectUID, cand)
			if err != nil {
				return err
			}
			if proven {
				if mutate {
					if err := recoverLegacyReturn(ctx, tx, writer, projectID, projectUID, projectName, cursor, cand, depClock); err != nil {
						return err
					}
				}
				continue
			}
			seen[cand.issueUID] = true
			blockingUIDs = append(blockingUIDs, cand.issueUID)
			refusal.Count++
			refusal.Issues = append(refusal.Issues, LocallyMovedIssue{
				UID:         cand.issueUID,
				ShortID:     cand.shortID,
				Title:       cand.title,
				ProjectName: projectName,
			})
			if err := addHome(cand.fromUID); err != nil {
				return err
			}
		}
	}

	if refusal.Count == 0 {
		return nil
	}
	if connected && mutate {
		if err := purgeOfflineMoveRelayOutboxTx(ctx, tx, projectID, projectUID, blockingUIDs); err != nil {
			return err
		}
	}
	return refusal
}

func offlineMoveScanCursor(ctx context.Context, tx *sql.Tx, projectID int64, projectUID string, connected bool) (int64, error) {
	if connected {
		var cursor int64
		err := tx.QueryRowContext(ctx, `SELECT push_cursor_event_id FROM federation_bindings WHERE project_id=$1`, projectID).Scan(&cursor)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return cursor, err
	}
	return heldCursorForProject(ctx, tx, projectUID)
}

func projectHadFederationHistory(ctx context.Context, tx *sql.Tx, projectID int64, projectUID, origin string) (bool, error) {
	var had bool
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1)
 OR EXISTS(SELECT 1 FROM meta WHERE key=$2)
 OR EXISTS(SELECT 1 FROM events e WHERE e.project_id=$1
   AND (e.type IN (`+FederationSnapshotEventTypesSQL()+`) OR NOT `+localOrFormerOriginSQL("e", "$3")+`))`,
		projectID, FederationHeldCursorPrefix+projectUID, origin).Scan(&had)
	return had, err
}

func purgeOfflineMoveRelayOutboxTx(ctx context.Context, tx *sql.Tx, projectID int64, projectUID string, issueUIDs []string) error {
	for _, issueUID := range issueUIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM federation_relay_outbox
 WHERE project_uid=$1 AND acknowledged=0 AND stream=$2
   AND source_uid IN (SELECT uid FROM events WHERE project_id=$3 AND issue_uid=$4)`,
			projectUID, RelayStreamEvent, projectID, issueUID); err != nil {
			return fmt.Errorf("purge offline move relay outbox: %w", err)
		}
	}
	return nil
}

// RelayUpstreamDeliveriesOwedWithoutOfflineMoves reports whether bindingUID
// still owes upstream deliveries for work other than blocking offline moves,
// allowing an operator on a stuck upgraded bridge to disconnect and repair.
func RelayUpstreamDeliveriesOwedWithoutOfflineMoves(ctx context.Context, tx *sql.Tx, projectUID, bindingUID, origin string) (bool, error) {
	var anyOwed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_relay_outbox
 WHERE project_uid=$1 AND binding_uid=$2 AND acknowledged=0)`, projectUID, bindingUID).Scan(&anyOwed); err != nil || !anyOwed {
		return anyOwed, err
	}
	var projectID int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE uid=$1`, projectUID).Scan(&projectID); err != nil {
		return true, err
	}
	err := CheckOfflineMovesTx(ctx, tx, projectID, PrivateIssueWriter{Origin: origin}, false, true, false)
	refusal, ok := errors.AsType[*PrivateIssuesError](err)
	if !ok {
		return true, err
	}
	blocked := make(map[string]bool, len(refusal.Issues))
	for _, issue := range refusal.Issues {
		blocked[issue.UID] = true
	}
	rows, err := tx.QueryContext(ctx, `SELECT o.stream, COALESCE(e.issue_uid,'')
 FROM federation_relay_outbox o
 LEFT JOIN events e ON e.project_id=$3 AND e.uid=o.source_uid
 WHERE o.project_uid=$1 AND o.binding_uid=$2 AND o.acknowledged=0`, projectUID, bindingUID, projectID)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var stream, issueUID string
		if err := rows.Scan(&stream, &issueUID); err != nil {
			return false, err
		}
		if stream != RelayStreamEvent || !blocked[issueUID] {
			return true, nil
		}
	}
	return false, rows.Err()
}

// DeleteOfflineMoveMarksForIssue removes offline-move markers for a purged issue.
func DeleteOfflineMoveMarksForIssue(ctx context.Context, exec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, issueUID string) error {
	// Key layout: OfflineMovePrefix + 26-char projectUID + "." + issueUID.
	start := strconv.Itoa(len(OfflineMovePrefix) + privateIssueUIDLen + 2)
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	if _, err := exec.ExecContext(ctx, `DELETE FROM meta WHERE substr(key,1,length($1))=$1 AND substr(key,`+start+`)=$2`,
		OfflineMovePrefix, issueUID); err != nil {
		return fmt.Errorf("delete offline move marks for issue: %w", err)
	}
	return nil
}

// DeleteOfflineMoveMarksForProject removes offline-move markers owned by a
// purged project while keeping markers in other projects intact.
func DeleteOfflineMoveMarksForProject(ctx context.Context, exec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, projectID int64) error {
	if _, err := exec.ExecContext(ctx, `DELETE FROM meta WHERE substr(key,1,length($1 || (SELECT uid FROM projects WHERE id=$2) || '.')) = ($1 || (SELECT uid FROM projects WHERE id=$2) || '.')`,
		OfflineMovePrefix, projectID); err != nil {
		return fmt.Errorf("delete offline move marks for project: %w", err)
	}
	return nil
}

// ReplaceOfflineMoveProject updates offline-move marker keys and origin values
// when a project takes a new UID via adoption or merge.
func ReplaceOfflineMoveProject(ctx context.Context, tx *sql.Tx, fromUID, toUID string) error {
	if fromUID == toUID {
		return nil
	}
	prefix := offlineMoveProjectPrefix(fromUID)
	rows, err := tx.QueryContext(ctx, `SELECT key, value FROM meta WHERE substr(key,1,length($1))=$1`, prefix)
	if err != nil {
		return fmt.Errorf("list offline move markers to rekey: %w", err)
	}
	type pair struct{ key, value string }
	var rekey []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.key, &p.value); err != nil {
			_ = rows.Close()
			return err
		}
		rekey = append(rekey, p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, p := range rekey {
		issueUID := strings.TrimPrefix(p.key, prefix)
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, p.key); err != nil {
			return err
		}
		if p.value == toUID {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			OfflineMoveMetaKey(toUID, issueUID), p.value); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE meta SET value=$1 WHERE substr(key,1,length($2))=$2 AND value=$3`,
		toUID, OfflineMovePrefix, fromUID); err != nil {
		return fmt.Errorf("update offline move marker origin: %w", err)
	}
	return nil
}
