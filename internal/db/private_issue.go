package db

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// PrivateIssuePrefix keys the mark that keeps an issue off every hub. The user
// sets it by moving an issue out of a disconnected shared project, and removes
// it by moving the issue back. The key ends with the issue UID; the value names
// the shared project it left and the event that moved it out, and ends with
// privateIssueShared once the user shared the project that holds it.
//
// The project that holds a marked issue and the one it left are never shared at
// the same time. While the holder is not shared, every hub stream ignores the
// issue. Once the user shares the holder, that hub's stream applies as usual,
// and the project that the issue left cannot reconnect.
const PrivateIssuePrefix = "federation_private_issue."

const (
	privateIssueUIDLen = 26
	privateIssueShared = ".shared"
)

// federationPrivateMark acknowledges a local event that must not reach the hub
// because it belongs to a private issue. Unlike "1" it does not claim that the
// hub has the event, and unlike "local" it does not block later moves.
const federationPrivateMark = "private"

// privateIssueJoin pairs each mark with its issue row.
var privateIssueJoin = `meta m JOIN issues i ON i.uid=substr(m.key,` + strconv.Itoa(len(PrivateIssuePrefix)+1) + `)
 AND m.key>='` + PrivateIssuePrefix + `' AND m.key<'federation_private_issuf'
 AND substr(m.key,1,` + strconv.Itoa(len(PrivateIssuePrefix)) + `)='` + PrivateIssuePrefix + `'`

// sharedHolderSQL reports whether a project takes part in federation, or is the
// placeholder where a hub's move left an issue.
func sharedHolderSQL(alias string) string {
	return `(EXISTS (SELECT 1 FROM federation_bindings WHERE project_id=` + alias + `.id)
 OR EXISTS (SELECT 1 FROM meta WHERE key='` + FederationRetainedProjectPrefix + `' || ` + alias + `.uid))`
}

// LocallyMovedIssue is an issue that the user moved out of a disconnected
// shared project into another local project.
type LocallyMovedIssue struct {
	UID         string
	ShortID     string
	Title       string
	ProjectName string
}

// ErrPrivateIssueSharedElsewhere refuses to return an issue to a shared project
// after its holder was shared through another hub: the edits made there are not
// this computer's to publish.
var ErrPrivateIssueSharedElsewhere = errors.New("issue was shared through another hub after it left this project; create a new issue here and link to it instead")

// ErrPrivateIssues matches every PrivateIssuesError.
var ErrPrivateIssues = errors.New("project sharing would expose or change private issues")

// PrivateIssuesError refuses to share a project because of private issues.
type PrivateIssuesError struct {
	// Count is the number of private issues. Issues names those in projects
	// that the caller may see.
	Count  int
	Issues []LocallyMovedIssue
	// Homes names the disconnected shared projects that the issues left, as
	// far as the caller may see them.
	Homes []string
	// HeldElsewhere reports that the issues left the project being shared for
	// one that is already shared. Otherwise the project being shared holds them.
	HeldElsewhere bool
	// HomeConnected reports that a project the issues left is connected now.
	HomeConnected bool
}

func (e *PrivateIssuesError) Error() string {
	list := ""
	if refs := e.refs(); refs != "" {
		list = ": " + refs
	}
	if e.HeldElsewhere {
		return fmt.Sprintf("another shared project holds %d issue(s) that you moved out of %s%s", e.Count, e.homes(), list)
	}
	return fmt.Sprintf("project holds %d private issue(s) that you moved out of %s while it was disconnected%s", e.Count, e.homes(), list)
}

func (e *PrivateIssuesError) refs() string {
	const shown = 10
	refs := make([]string, 0, shown+1)
	for _, issue := range e.Issues[:min(len(e.Issues), shown)] {
		refs = append(refs, issue.ProjectName+"#"+issue.ShortID)
	}
	if more := e.Count - len(refs); more > 0 && len(refs) > 0 {
		refs = append(refs, fmt.Sprintf("and %d more", more))
	}
	return strings.Join(refs, ", ")
}

func (e *PrivateIssuesError) homes() string {
	if len(e.Homes) == 0 {
		return "a shared project"
	}
	return strings.Join(e.Homes, ", ")
}

// Hint says how to make the project shareable.
func (e *PrivateIssuesError) Hint() string {
	if e.HeldElsewhere {
		return "disconnect the project that holds these issues, then retry; a project that this computer serves as hub cannot be disconnected"
	}
	if e.HomeConnected {
		return "disconnect " + e.homes() + " first; to share both projects, also move these issues back to it"
	}
	return "move these issues back to " + e.homes() + ", then retry"
}

// Is makes errors.Is(err, ErrPrivateIssues) match.
func (e *PrivateIssuesError) Is(target error) bool { return target == ErrPrivateIssues }

// federationUnacceptedLocalSQL identifies local events the hub does not have:
// those it refused after a rejoin and those of private issues.
func federationUnacceptedLocalSQL(alias string) string {
	return federationMarkedEventSQL(alias, `'local','`+federationPrivateMark+`'`)
}

// FederationPrivateEventSQL identifies local events kept off the hub because
// they belong to a private issue.
func FederationPrivateEventSQL(alias string) string {
	return federationMarkedEventSQL(alias, `'`+federationPrivateMark+`'`)
}

// WithheldEventSQL identifies the kept-back events of an issue that is private
// now. They exist only on this computer, so a hub's replacement of the
// project's history must not delete them.
func WithheldEventSQL(alias string) string {
	return `(` + FederationPrivateEventSQL(alias) + ` AND EXISTS (SELECT 1 FROM meta WHERE key='` + PrivateIssuePrefix + `' || ` + alias + `.issue_uid))`
}

// privateEventIssueSQL reports whether another, unshared project holds the
// event's issue privately. That project never reads the hub's history of it.
func privateEventIssueSQL(alias string) string {
	return `EXISTS (SELECT 1 FROM issues i JOIN projects p ON p.id=i.project_id JOIN meta m ON m.key='` + PrivateIssuePrefix + `' || i.uid
 WHERE i.uid=` + alias + `.issue_uid AND i.project_id<>` + alias + `.project_id AND NOT ` + sharedHolderSQL("p") + `)`
}

func federationMarkedEventSQL(alias, values string) string {
	return `EXISTS (SELECT 1 FROM meta WHERE key='` + FederationAcknowledgedEventPrefix + `' || (SELECT uid FROM projects WHERE id=` + alias + `.project_id) || '.' || ` + alias + `.uid AND value IN (` + values + `))`
}

// PreparePrivateIssuesForShare runs before a project joins or becomes a hub.
// It refuses while the project holds a private issue that left a connected
// project, or that left the project being shared for another shared one. When
// the project was shared before, it also marks issues that left it before marks
// existed.
//
// A rejoin binds a project that the hub already knows. It writes no baseline
// that could introduce private issues to that hub, so it refuses all of them.
func PreparePrivateIssuesForShare(ctx context.Context, tx *sql.Tx, projectID int64, rejoin bool) error {
	// A purged home has no copy left to protect against, and no project to
	// move the issue back to.
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key IN (SELECT m.key FROM `+privateIssueJoin+`
 WHERE i.project_id=$1 AND NOT EXISTS (SELECT 1 FROM projects h WHERE h.uid=substr(m.value,1,`+strconv.Itoa(privateIssueUIDLen)+`)))`, projectID); err != nil {
		return fmt.Errorf("release issues of a purged shared project: %w", err)
	}
	if err := checkHeldPrivateIssues(ctx, tx, projectID, rejoin); err != nil {
		return err
	}
	if !rejoin {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta m JOIN projects p ON m.key='`+FederationHeldCursorPrefix+`' || p.uid WHERE p.id=$1)`, projectID).Scan(&rejoin); err != nil {
			return err
		}
	}
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	if _, err := tx.ExecContext(ctx, `UPDATE meta SET value=value || '`+privateIssueShared+`' WHERE length(value)=`+strconv.Itoa(2*privateIssueUIDLen+1)+`
 AND key IN (SELECT m.key FROM `+privateIssueJoin+` WHERE i.project_id=$1)`, projectID); err != nil {
		return fmt.Errorf("record sharing of private issues: %w", err)
	}
	if !rejoin {
		return nil
	}
	away, err := privateIssuesOfProject(ctx, tx, projectID)
	if err != nil {
		return err
	}
	for _, issue := range away {
		if issue.marked {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) SELECT $1,uid || $2 FROM projects WHERE id=$3 ON CONFLICT(key) DO NOTHING`,
			PrivateIssuePrefix+issue.UID, "."+issue.moveUID, projectID); err != nil {
			return fmt.Errorf("mark issue moved out of a shared project: %w", err)
		}
	}
	return nil
}

// ListLocallyMovedIssues lists the private issues that left projectID, limited
// to projects the caller may see. It fails when they, or private issues that
// the project holds, prevent sharing it.
func ListLocallyMovedIssues(ctx context.Context, tx *sql.Tx, projectID int64) ([]LocallyMovedIssue, error) {
	var bound bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1)`, projectID).Scan(&bound); err != nil {
		return nil, err
	}
	if !bound {
		if err := checkHeldPrivateIssues(ctx, tx, projectID, true); err != nil {
			return nil, err
		}
	}
	away, err := privateIssuesOfProject(ctx, tx, projectID)
	if err != nil {
		return nil, err
	}
	var issues []LocallyMovedIssue
	for _, issue := range away {
		if !issue.deleted && ProjectAttributionVisible(ctx, issue.projectUID) {
			issues = append(issues, issue.LocallyMovedIssue)
		}
	}
	return issues, nil
}

type awayIssue struct {
	LocallyMovedIssue
	projectUID, moveUID     string
	marked, shared, deleted bool
}

// privateIssuesOfProject returns the private issues that left projectID,
// including unmarked ones that moved before marks existed.
func privateIssuesOfProject(ctx context.Context, tx *sql.Tx, projectID int64) ([]awayIssue, error) {
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT i.uid,i.short_id,i.title,i.deleted_at IS NOT NULL,p.uid,p.name,
 `+sharedHolderSQL("p")+`,away.marked FROM (
  SELECT i.id,1 AS marked FROM `+privateIssueJoin+`
   WHERE i.project_id<>$1 AND (substr(m.value,1,`+strconv.Itoa(privateIssueUIDLen)+`)=(SELECT uid FROM projects WHERE id=$1)
    OR EXISTS(SELECT 1 FROM events e WHERE e.issue_uid=i.uid AND e.project_id=$1))
  UNION ALL
  SELECT DISTINCT i.id,0 FROM events e JOIN issues i ON i.uid=e.issue_uid AND i.project_id<>$1
   WHERE e.project_id=$1 AND NOT EXISTS(SELECT 1 FROM meta m WHERE m.key='`+PrivateIssuePrefix+`' || i.uid)
 ) away JOIN issues i ON i.id=away.id JOIN projects p ON p.id=i.project_id ORDER BY p.name,i.id`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list issues moved out of a shared project: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var candidates []awayIssue
	for rows.Next() {
		var issue awayIssue
		var marked int
		if err := rows.Scan(&issue.UID, &issue.ShortID, &issue.Title, &issue.deleted, &issue.projectUID, &issue.ProjectName, &issue.shared, &marked); err != nil {
			return nil, err
		}
		issue.marked = marked == 1
		candidates = append(candidates, issue)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var away []awayIssue
	refusal := &PrivateIssuesError{HeldElsewhere: true}
	for _, issue := range candidates {
		if !issue.marked {
			// Without a mark, only an issue whose last move was local left the
			// project at the user's request. A hub's move carries a snapshot.
			var payload string
			err := tx.QueryRowContext(ctx, `SELECT uid,payload FROM events WHERE issue_uid=$1 AND type='issue.moved' ORDER BY id DESC LIMIT 1`, issue.UID).Scan(&issue.moveUID, &payload)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if !isLocalMove(payload) {
				continue
			}
		}
		if issue.shared {
			refusal.Count++
			if ProjectAttributionVisible(ctx, issue.projectUID) {
				refusal.Issues = append(refusal.Issues, issue.LocallyMovedIssue)
			}
		}
		away = append(away, issue)
	}
	if refusal.Count > 0 {
		var name string
		if err := tx.QueryRowContext(ctx, `SELECT name FROM projects WHERE id=$1`, projectID).Scan(&name); err != nil {
			return nil, err
		}
		refusal.Homes = []string{name}
		return nil, refusal
	}
	return away, nil
}

// checkHeldPrivateIssues refuses to share a project that holds an issue the
// user moved there from another shared project. Unless all is set, only issues
// that a connected project still knows count.
func checkHeldPrivateIssues(ctx context.Context, tx *sql.Tx, projectID int64, all bool) error {
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT i.uid,i.short_id,i.title,p.name,h.uid,h.name,
 EXISTS(SELECT 1 FROM federation_bindings b WHERE b.project_id=h.id
  OR (b.project_id<>i.project_id AND EXISTS(SELECT 1 FROM events e WHERE e.issue_uid=i.uid AND e.project_id=b.project_id))) FROM `+privateIssueJoin+`
 JOIN projects p ON p.id=i.project_id JOIN projects h ON h.uid=substr(m.value,1,`+strconv.Itoa(privateIssueUIDLen)+`)
 WHERE i.project_id=$1 AND h.id<>$1 ORDER BY i.id`, projectID)
	if err != nil {
		return fmt.Errorf("list private issues held by project: %w", err)
	}
	defer func() { _ = rows.Close() }()
	refusal := &PrivateIssuesError{}
	for rows.Next() {
		var issue LocallyMovedIssue
		var homeUID, home string
		var connected bool
		if err := rows.Scan(&issue.UID, &issue.ShortID, &issue.Title, &issue.ProjectName, &homeUID, &home, &connected); err != nil {
			return err
		}
		if !all && !connected {
			continue
		}
		refusal.HomeConnected = refusal.HomeConnected || connected
		refusal.Count++
		refusal.Issues = append(refusal.Issues, issue)
		if ProjectAttributionVisible(ctx, homeUID) && !slices.Contains(refusal.Homes, home) {
			refusal.Homes = append(refusal.Homes, home)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if refusal.Count > 0 {
		return refusal
	}
	return nil
}

// isLocalMove reports whether a move was made outside federation. Moves from a
// federated project always carry the issue snapshot that hubs require.
func isLocalMove(payload string) bool {
	snapshot, ok := PayloadMap(jsontext.Value(payload))["snapshot"]
	return !ok || strings.TrimSpace(string(snapshot)) == "null"
}

// WithholdPrivateIssueEvents keeps a rejoining project from publishing edits
// made to an issue before the issue became private. It runs when the binding is
// created. Events the hub already accepted keep their state.
func WithholdPrivateIssueEvents(ctx context.Context, tx *sql.Tx, projectID int64, origin string) error {
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	_, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value)
 SELECT '`+FederationAcknowledgedEventPrefix+`' || p.uid || '.' || e.uid,'`+federationPrivateMark+`'
 FROM events e JOIN projects p ON p.id=e.project_id JOIN federation_bindings b ON b.project_id=p.id
 JOIN issues i ON i.uid=e.issue_uid AND i.project_id<>e.project_id
 JOIN meta m ON m.key='`+PrivateIssuePrefix+`' || i.uid
 WHERE e.project_id=$1 AND e.origin_instance_uid=$2 AND e.type IN (`+FederationPushEventTypesSQL()+`)
 AND e.id>b.push_cursor_event_id
 AND e.id>COALESCE((SELECT CAST(h.value AS BIGINT) FROM meta h WHERE h.key='`+FederationHeldCursorPrefix+`' || p.uid),0)
 AND NOT EXISTS(SELECT 1 FROM federation_event_provenance r WHERE r.project_uid=p.uid AND r.event_uid=e.uid)
 ON CONFLICT(key) DO NOTHING`, projectID, origin)
	if err != nil {
		return fmt.Errorf("withhold events of private issues: %w", err)
	}
	return nil
}

// PrivateIssueRecorder writes events to the shared project for returned issues.
type PrivateIssueRecorder struct {
	// Event stores an event that the hub did not get, under its existing UID.
	Event func(Event) error
	// Create stores the issue that move returned as a new one with its current
	// state, for a hub that no longer has it. See ReturnedIssuePayload.
	Create func(move Event) error
}

// ReturnedIssuePayload turns an issue snapshot into the payload of the
// issue.created event for a hub that purged the issue. A hub takes snapshots
// only as part of an adoption. Links stay local: their other ends may be
// private.
func ReturnedIssuePayload(snapshot string) (string, error) {
	fields := PayloadMap(jsontext.Value(snapshot))
	delete(fields, "links")
	raw, err := json.Marshal(fields, json.Deterministic(true))
	return string(raw), err
}

// ApplyPrivateIssueMoves updates the marks after a local move. An issue that
// leaves a disconnected shared project becomes private. An issue that returns
// to the shared project it left is published again: whatever the hub did not
// get is recorded once more in that project, after everything the hub said in
// the meantime.
func ApplyPrivateIssueMoves(ctx context.Context, tx *sql.Tx, postgres bool, origin string, fromID, toID int64, moves []Event, record PrivateIssueRecorder) error {
	var fromUID, toUID string
	if err := tx.QueryRowContext(ctx, `SELECT f.uid,t.uid FROM projects f,projects t WHERE f.id=$1 AND t.id=$2`, fromID, toID).Scan(&fromUID, &toUID); err != nil {
		return err
	}
	var leftShared bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE key=$1)
 AND NOT EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$2)`, FederationHeldCursorPrefix+fromUID, fromID).Scan(&leftShared); err != nil {
		return err
	}
	var returned, unpublished []Event
	for _, move := range moves {
		issueUID := EventIssueUID(move.IssueUID)
		var mark string
		err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, PrivateIssuePrefix+issueUID).Scan(&mark)
		if errors.Is(err, sql.ErrNoRows) {
			if leftShared {
				if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2)`, PrivateIssuePrefix+issueUID, fromUID+"."+move.UID); err != nil {
					return fmt.Errorf("mark private issue: %w", err)
				}
			}
			continue
		}
		if err != nil {
			return err
		}
		home, movedOut, _ := strings.Cut(mark, ".")
		if home != toUID {
			continue
		}
		movedOut, shared := strings.CutSuffix(movedOut, privateIssueShared)
		if shared {
			return ErrPrivateIssueSharedElsewhere
		}
		returned = append(returned, move)
		// A hub that purged the issue replaced the project's history without
		// it. Edits alone would then describe an issue that nobody created.
		var introduced bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE issue_uid=$1 AND project_id=$2 AND id<>$3 AND type IN ('issue.created','issue.snapshot','issue.moved'))`, issueUID, toID, move.ID).Scan(&introduced); err != nil {
			return err
		}
		if !introduced {
			if err := record.Create(move); err != nil {
				return fmt.Errorf("record returned issue: %w", err)
			}
			continue
		}
		events, err := unpublishedPrivateEvents(ctx, tx, toID, issueUID, movedOut, origin)
		if err != nil {
			return err
		}
		unpublished = append(unpublished, events...)
	}
	if len(returned) == 0 {
		return nil
	}
	slices.SortFunc(unpublished, func(a, b Event) int { return cmp.Compare(a.ID, b.ID) })
	ackKey := func(uid string) string { return FederationAcknowledgedEventPrefix + toUID + "." + uid }
	for _, event := range unpublished {
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, ackKey(event.UID)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE id=$1`, event.ID); err != nil {
			return err
		}
		if err := record.Event(event); err != nil {
			return fmt.Errorf("record returned issue event: %w", err)
		}
	}
	for _, move := range returned {
		issueUID := EventIssueUID(move.IssueUID)
		if err := DeletePrivateIssueMark(ctx, tx, issueUID); err != nil {
			return err
		}
		// The hub never saw the issue leave, so it gets no return either. Edits
		// that name an issue outside the shared project stay local too.
		//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value)
 SELECT '`+FederationAcknowledgedEventPrefix+`' || p.uid || '.' || e.uid,'`+federationPrivateMark+`'
 FROM events e JOIN projects p ON p.id=e.project_id
 WHERE e.project_id=$1 AND e.issue_uid=$2 AND e.id>=$3
 AND (e.id=$3 OR `+FederationEventReferencesMovedIssueSQL("e", postgres)+`)
 ON CONFLICT(key) DO NOTHING`, toID, issueUID, move.ID); err != nil {
			return fmt.Errorf("keep the return move local: %w", err)
		}
	}
	return nil
}

// unpublishedPrivateEvents returns the local events of a private issue that its
// shared project's hub does not have: those withheld in that project or not yet
// offered to the hub, and those written elsewhere after the issue left it.
func unpublishedPrivateEvents(ctx context.Context, tx *sql.Tx, homeID int64, issueUID, movedOut, origin string) ([]Event, error) {
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT e.id,e.uid,e.issue_id,e.issue_uid,e.related_issue_id,e.related_issue_uid,e.type,e.actor,e.payload,e.created_at
 FROM events e WHERE e.issue_uid=$1 AND e.origin_instance_uid=$2 AND e.type<>'issue.moved' AND e.type IN (`+FederationPushEventTypesSQL()+`)
 AND ((e.project_id=$3 AND `+FederationPrivateEventSQL("e")+`)
  OR (e.project_id=$3 AND `+FederationUnresolvedEventSQL("e")+`
   AND e.id>(SELECT CAST(h.value AS BIGINT) FROM meta h JOIN projects hp ON h.key='`+FederationHeldCursorPrefix+`' || hp.uid WHERE hp.id=e.project_id)
   AND NOT EXISTS(SELECT 1 FROM federation_event_provenance r JOIN projects rp ON rp.uid=r.project_uid WHERE rp.id=e.project_id AND r.event_uid=e.uid))
  OR (e.project_id<>$3 AND e.id>(SELECT moved.id FROM events moved WHERE moved.uid=$4)))
 ORDER BY e.id`, issueUID, origin, homeID, movedOut)
	if err != nil {
		return nil, fmt.Errorf("list unpublished events of private issue: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var events []Event
	for rows.Next() {
		var event Event
		var createdAt any // PostgreSQL stores text; SQLite's driver parses it.
		if err := rows.Scan(&event.ID, &event.UID, &event.IssueID, &event.IssueUID, &event.RelatedIssueID, &event.RelatedIssueUID, &event.Type, &event.Actor, &event.Payload, &createdAt); err != nil {
			return nil, err
		}
		switch at := createdAt.(type) {
		case time.Time:
			event.CreatedAt = at
		case string:
			if event.CreatedAt, err = time.Parse(time.RFC3339Nano, at); err != nil {
				return nil, fmt.Errorf("parse event time: %w", err)
			}
		default:
			return nil, fmt.Errorf("event %s has an unsupported time %T", event.UID, createdAt)
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// ReturnedPrivateIssues lists the issues of a project that were private and
// came back. While they were away the project's rows did not follow the hub,
// so a join rebuilds them from the events that arrived in the meantime.
func ReturnedPrivateIssues(ctx context.Context, tx *sql.Tx, projectID int64) ([]string, error) {
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT i.uid FROM events e JOIN issues i ON i.uid=e.issue_uid AND i.project_id=e.project_id
 WHERE e.project_id=$1 AND e.type='issue.moved' AND `+FederationPrivateEventSQL("e")+` ORDER BY i.uid`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list returned private issues: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var uids []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		uids = append(uids, uid)
	}
	return uids, rows.Err()
}

// DeletePrivateIssueMark removes the mark of an issue that returned or was purged.
func DeletePrivateIssueMark(ctx context.Context, exec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, issueUID string) error {
	if _, err := exec.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, PrivateIssuePrefix+issueUID); err != nil {
		return fmt.Errorf("delete private issue mark: %w", err)
	}
	return nil
}

// ReplacePrivateIssueHome follows a shared project that takes another UID, by
// adoption or by a merge into toUID. Issues that toUID holds are home again.
func ReplacePrivateIssueHome(ctx context.Context, tx *sql.Tx, fromUID, toUID string) error {
	if fromUID == toUID {
		return nil
	}
	length := strconv.Itoa(privateIssueUIDLen)
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	if _, err := tx.ExecContext(ctx, `UPDATE meta SET value=$1 || substr(value,`+strconv.Itoa(privateIssueUIDLen+1)+`)
 WHERE key IN (SELECT m.key FROM `+privateIssueJoin+` WHERE substr(m.value,1,`+length+`)=$2)`, toUID, fromUID); err != nil {
		return fmt.Errorf("follow shared project of private issues: %w", err)
	}
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key IN (SELECT m.key FROM `+privateIssueJoin+`
 JOIN projects p ON p.id=i.project_id WHERE p.uid=$1 AND substr(m.value,1,`+length+`)=$1)`, toUID); err != nil {
		return fmt.Errorf("release issues of a merged shared project: %w", err)
	}
	return nil
}

// CheckPrivateIssueMerge refuses to merge a project into the shared project
// that its private issues left. Moving them back also publishes their edits,
// which a merge would leave behind.
func CheckPrivateIssueMerge(ctx context.Context, tx *sql.Tx, sourceID int64, targetUID string) error {
	err := checkHeldPrivateIssues(ctx, tx, sourceID, true)
	refusal, ok := errors.AsType[*PrivateIssuesError](err)
	if !ok {
		return err
	}
	var returning bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+privateIssueJoin+`
 WHERE i.project_id=$1 AND substr(m.value,1,`+strconv.Itoa(privateIssueUIDLen)+`)=$2)`, sourceID, targetUID).Scan(&returning); err != nil {
		return err
	}
	if returning {
		return refusal
	}
	return nil
}

// dropPrivateIssues removes private issues that an unshared project holds from
// the fold of projectID, so nothing a hub sends can move, change or recreate
// them.
func dropPrivateIssues(ctx context.Context, tx *sql.Tx, p FoldProjection, projectID int64) error {
	if len(p.Issues) == 0 {
		return nil
	}
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT i.uid FROM `+privateIssueJoin+` JOIN projects p ON p.id=i.project_id
 WHERE i.project_id<>$1 AND NOT `+sharedHolderSQL("p"), projectID)
	if err != nil {
		return fmt.Errorf("list private issues: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return err
		}
		delete(p.Issues, uid)
	}
	return rows.Err()
}

// privateIssueInStreamSQL reports whether the hub stream of replica project p
// carries its own copy of issue i, which is private here.
var privateIssueInStreamSQL = `EXISTS(SELECT 1 FROM events e WHERE e.issue_uid=i.uid AND e.project_id=p.id
 AND e.type IN ('issue.created','issue.moved',` + FederationSnapshotEventTypesSQL() + `) AND NOT ` + FederationPrivateEventSQL("e") + `)`

// PrivateIssueInStream reports whether the hub stream of the replica streamUID
// carries its own copy of an issue that is private here.
func PrivateIssueInStream(ctx context.Context, q MoveQuery, issueUID, streamUID string) (bool, error) {
	var inStream bool
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issues i JOIN projects p ON p.uid=$2 AND p.id<>i.project_id
 JOIN federation_bindings b ON b.project_id=p.id AND b.role='spoke'
 JOIN meta m ON m.key='`+PrivateIssuePrefix+`' || i.uid
 WHERE i.uid=$1 AND `+privateIssueInStreamSQL+`)`, issueUID, streamUID).Scan(&inStream)
	return inStream, err
}

// RelayPrivateHistory tells a relay which of a replica's retained events its
// peers may get although they name an issue that is private on the relay.
type RelayPrivateHistory struct {
	projectID int64
	origin    string
	issues    map[string]bool
}

// LoadRelayPrivateHistory finds the private issues in the replica's stream.
func LoadRelayPrivateHistory(ctx context.Context, tx *sql.Tx, projectID int64) (RelayPrivateHistory, error) {
	h := RelayPrivateHistory{projectID: projectID, issues: map[string]bool{}}
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT i.uid FROM `+privateIssueJoin+`
 JOIN projects p ON p.id=$1 AND p.id<>i.project_id
 JOIN federation_bindings b ON b.project_id=p.id AND b.role='spoke'
 WHERE `+privateIssueInStreamSQL, projectID)
	if err != nil {
		return h, fmt.Errorf("list private issues in relay stream: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return h, err
		}
		h.issues[uid] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(h.issues) == 0 {
		return h, err
	}
	err = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='instance_uid'`).Scan(&h.origin)
	return h, err
}

// SharedIssues returns the private issues that the event may name, or nil when
// the hub does not have the event.
func (h RelayPrivateHistory) SharedIssues(ctx context.Context, tx *sql.Tx, eventUID string) (map[string]bool, error) {
	if len(h.issues) == 0 {
		return nil, nil
	}
	var received bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_event_provenance r JOIN projects p ON p.uid=r.project_uid WHERE p.id=$1 AND r.event_uid=$2)`, h.projectID, eventUID).Scan(&received); err != nil {
		return nil, err
	}
	if !received {
		var err error
		if received, err = IsFederationEventAcknowledged(ctx, tx, h.projectID, eventUID, h.origin); err != nil || !received {
			return nil, err
		}
	}
	return maps.Clone(h.issues), nil
}
