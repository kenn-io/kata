package db

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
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
// the shared project it left and the clock of the oldest event that its hub does
// not have, and ends with privateIssueShared once the user shared the project
// that holds it.
//
// The events that the hub does not have move along with the issue. The project
// it left keeps only what the hub knows, so nothing that happens to that
// project, or to one the issue passed through, can publish or lose them.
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

// ErrPrivateIssueGoneFromHub refuses to return an issue that the shared
// project's hub left out of its latest history, usually because it purged it.
var ErrPrivateIssueGoneFromHub = errors.New("this project's hub no longer has the issue; if you just reconnected, sync and retry, otherwise create a new issue here")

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
	// OfflineMove reports that the issues moved into this disconnected shared
	// project and must move back out before it can reconnect or sync.
	OfflineMove bool
	// Connected reports that the project holding offline moves is already bound.
	Connected bool
	// ProjectName names the project holding offline moves, when known.
	ProjectName string
}

func (e *PrivateIssuesError) Error() string {
	list := ""
	if refs := e.refs(); refs != "" {
		list = ": " + refs
	}
	if e.OfflineMove {
		if len(e.Homes) > 0 {
			return fmt.Sprintf("project holds %d task(s) moved from %s while disconnected%s", e.Count, e.homes(), list)
		}
		return fmt.Sprintf("project holds %d task(s) moved here while disconnected%s", e.Count, list)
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
	if e.OfflineMove {
		target := "these tasks"
		if e.Count == 1 {
			target = "it"
		}
		moveStep := "move " + target + " to another local project"
		if len(e.Homes) > 0 {
			moveStep = "move " + target + " back to " + e.homes()
		}
		if e.Connected {
			project := e.ProjectName
			if project == "" {
				project = "this project"
			}
			return fmt.Sprintf("disconnect %s, %s, then reconnect", project, moveStep)
		}
		return moveStep + ", then retry"
	}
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
// they belong to a private issue: its return, and links to issues elsewhere.
func FederationPrivateEventSQL(alias string) string {
	return federationMarkedEventSQL(alias, `'`+federationPrivateMark+`'`)
}

// FederationResolvedEventSQL identifies events the push resolved ahead of its
// cursor: those the hub accepted out of order and those an operator skipped.
func FederationResolvedEventSQL(alias string) string {
	return federationMarkedEventSQL(alias, `'1'`)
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
func PreparePrivateIssuesForShare(ctx context.Context, tx *sql.Tx, projectID int64, rejoin bool, writer PrivateIssueWriter) error {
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
	if err := CheckOfflineMovesTx(ctx, tx, projectID, writer, rejoin, false, true); err != nil {
		return err
	}
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	if _, err := tx.ExecContext(ctx, `UPDATE meta SET value=value || '`+privateIssueShared+`' WHERE value NOT LIKE '%`+privateIssueShared+`'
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
		if err := makeIssuePrivate(ctx, tx, writer, projectID, issue.holderID, issue.UID, issue.left); err != nil {
			return err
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
		if err := CheckOfflineMovesTx(ctx, tx, projectID, PrivateIssueWriter{}, true, false, false); err != nil {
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
	projectUID              string
	holderID                int64
	left                    EventHLCTimestamp
	marked, shared, deleted bool
}

// privateIssuesOfProject returns the private issues that left projectID,
// including unmarked ones that moved before marks existed.
func privateIssuesOfProject(ctx context.Context, tx *sql.Tx, projectID int64) ([]awayIssue, error) {
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT i.uid,i.short_id,i.title,i.deleted_at IS NOT NULL,p.id,p.uid,p.name,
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
		if err := rows.Scan(&issue.UID, &issue.ShortID, &issue.Title, &issue.deleted, &issue.holderID, &issue.projectUID, &issue.ProjectName, &issue.shared, &marked); err != nil {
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
			var local bool
			var err error
			if issue.left, local, err = localDeparture(ctx, tx, issue.UID, projectID); err != nil {
				return nil, err
			}
			if !local {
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

// localDeparture returns when the user moved an unmarked issue out of projectID.
// It reports false when the issue's last move came from a hub.
func localDeparture(ctx context.Context, tx *sql.Tx, issueUID string, projectID int64) (EventHLCTimestamp, bool, error) {
	// Skip private return and cancelled offline-move events so an A -> C -> A
	// detour does not look like a local departure from C on a later reconnect.
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT e.payload,e.hlc_physical_ms,e.hlc_counter,p.uid FROM events e JOIN projects p ON p.id=$2
 WHERE e.issue_uid=$1 AND e.type='issue.moved' AND NOT `+FederationPrivateEventSQL("e")+` ORDER BY e.id DESC`, issueUID, projectID)
	if err != nil {
		return EventHLCTimestamp{}, false, fmt.Errorf("find move out of a shared project: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var left EventHLCTimestamp
	local := false
	for rows.Next() {
		var payload, projectUID string
		var clock EventHLCTimestamp
		if err := rows.Scan(&payload, &clock.PhysicalMS, &clock.Counter, &projectUID); err != nil {
			return EventHLCTimestamp{}, false, err
		}
		if !local && !isLocalMove(payload) {
			return EventHLCTimestamp{}, false, nil
		}
		local, left = true, clock
		if from, _ := StringValue(PayloadMap(jsontext.Value(payload))["from_project_uid"]); from == projectUID {
			break
		}
	}
	return left, local, rows.Err()
}

// checkHeldPrivateIssues refuses to share a project that holds an issue the
// user moved there from another shared project. Unless all is set, only issues
// that a connected project still knows count. A project that an issue merely
// passed through holds nothing but this computer's own moves of it.
func checkHeldPrivateIssues(ctx context.Context, tx *sql.Tx, projectID int64, all bool) error {
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT i.uid,i.short_id,i.title,p.name,h.uid,h.name,
 EXISTS(SELECT 1 FROM federation_bindings b WHERE b.project_id=h.id
  OR (b.project_id<>i.project_id AND EXISTS(SELECT 1 FROM events e WHERE e.issue_uid=i.uid AND e.project_id=b.project_id
   AND NOT (e.type='issue.moved' AND e.origin_instance_uid=(SELECT value FROM meta WHERE key='instance_uid'))))) FROM `+privateIssueJoin+`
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

func clockOfEvent(event Event) EventHLCTimestamp {
	return EventHLCTimestamp{PhysicalMS: event.HLCPhysicalMS, Counter: event.HLCCounter}
}

// PrivateIssueWriter gives the marks what differs between the two databases.
type PrivateIssueWriter struct {
	Postgres bool
	// Origin is this computer's instance UID.
	Origin string
	// Rehash recomputes the content hashes of events that changed project.
	Rehash func(eventIDs []int64) error
	// Record stores an event in the project that an issue returns to, under its
	// existing UID and with a new clock.
	Record func(Event) error
}

// makeIssuePrivate marks an issue that left homeID for holderID, and moves the
// events along that the hub of homeID does not have.
func makeIssuePrivate(ctx context.Context, tx *sql.Tx, writer PrivateIssueWriter, homeID, holderID int64, issueUID string, left EventHLCTimestamp) error {
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	unpublished, err := localIssueEvents(ctx, tx, issueUID, writer.Origin, ` AND e.project_id=$3 AND (`+FederationPrivateEventSQL("e")+`
 OR (`+FederationUnresolvedEventSQL("e")+`
  AND e.id>COALESCE((SELECT CAST(h.value AS BIGINT) FROM meta h JOIN projects hp ON h.key='`+FederationHeldCursorPrefix+`' || hp.uid WHERE hp.id=e.project_id),0)
  AND NOT EXISTS(SELECT 1 FROM federation_event_provenance r JOIN projects rp ON rp.uid=r.project_uid WHERE rp.id=e.project_id AND r.event_uid=e.uid)))`, homeID)
	if err != nil {
		return err
	}
	since, err := privateEventsSince(ctx, tx, writer, homeID, issueUID, left)
	if err != nil {
		return err
	}
	for _, event := range unpublished {
		if clock := clockOfEvent(event); CompareEventHLC(clock, left) < 0 {
			left = clock
		}
	}
	if err := carryPrivateEvents(ctx, tx, writer, holderID, append(unpublished, since...)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) SELECT $1,uid || $2 FROM projects WHERE id=$3`,
		PrivateIssuePrefix+issueUID, fmt.Sprintf(".%d.%d", left.PhysicalMS, left.Counter), homeID); err != nil {
		return fmt.Errorf("mark private issue: %w", err)
	}
	return nil
}

// carryPrivateEvents moves events to the project that now holds their issue.
func carryPrivateEvents(ctx context.Context, tx *sql.Tx, writer PrivateIssueWriter, holderID int64, events []Event) error {
	var ids []int64
	for _, event := range events {
		if event.ProjectID == holderID {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1 || (SELECT uid FROM projects WHERE id=$2) || $3`, FederationAcknowledgedEventPrefix, event.ProjectID, "."+event.UID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE events SET project_id=$1,project_name=(SELECT name FROM projects WHERE id=$1) WHERE id=$2`, holderID, event.ID); err != nil {
			return fmt.Errorf("move event of private issue: %w", err)
		}
		ids = append(ids, event.ID)
	}
	if len(ids) == 0 {
		return nil
	}
	return writer.Rehash(ids)
}

// privateEventsSince returns the events of a private issue outside its shared
// project, from the given clock on.
func privateEventsSince(ctx context.Context, tx *sql.Tx, writer PrivateIssueWriter, homeID int64, issueUID string, since EventHLCTimestamp) ([]Event, error) {
	return localIssueEvents(ctx, tx, issueUID, writer.Origin, ` AND e.project_id<>$3
 AND (e.hlc_physical_ms>$4 OR (e.hlc_physical_ms=$4 AND e.hlc_counter>=$5))`, homeID, since.PhysicalMS, since.Counter)
}

type privateMark struct {
	home   string
	homeID int64 // Zero when the shared project was purged.
	since  EventHLCTimestamp
	shared bool
}

// loadPrivateMark returns sql.ErrNoRows for an issue that is not private.
func loadPrivateMark(ctx context.Context, tx *sql.Tx, issueUID string) (privateMark, error) {
	var mark privateMark
	var value string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, PrivateIssuePrefix+issueUID).Scan(&value); err != nil {
		return mark, err
	}
	value, mark.shared = strings.CutSuffix(value, privateIssueShared)
	var clock string
	mark.home, clock, _ = strings.Cut(value, ".")
	if _, err := fmt.Sscanf(clock, "%d.%d", &mark.since.PhysicalMS, &mark.since.Counter); err != nil {
		return mark, fmt.Errorf("read private mark of issue %s: %w", issueUID, err)
	}
	err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT id FROM projects WHERE uid=$1),0)`, mark.home).Scan(&mark.homeID)
	return mark, err
}

// returningPrivateEvents returns the events to publish when a private issue
// moves back to the shared project toID, or the reason why it cannot.
func returningPrivateEvents(ctx context.Context, tx *sql.Tx, writer PrivateIssueWriter, toID int64, issueUID string, mark privateMark) ([]Event, error) {
	if mark.shared {
		return nil, ErrPrivateIssueSharedElsewhere
	}
	events, err := privateEventsSince(ctx, tx, writer, toID, issueUID, mark.since)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(events, func(event Event) bool { return event.Type == "issue.created" }) {
		return events, nil
	}
	// A hub that purged the issue replaced the project's history without it.
	// Edits alone would then describe an issue that nobody created. The return
	// move itself, when it is already recorded, introduces nothing.
	var introduced bool
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e WHERE e.issue_uid=$1 AND e.project_id=$2
 AND (e.type IN ('issue.created','issue.snapshot') OR (e.type='issue.moved' AND NOT `+FederationPrivateEventSQL("e")+`
  AND (e.hlc_physical_ms<$3 OR (e.hlc_physical_ms=$3 AND e.hlc_counter<$4) OR e.origin_instance_uid<>$5))))`,
		issueUID, toID, mark.since.PhysicalMS, mark.since.Counter, writer.Origin).Scan(&introduced); err != nil {
		return nil, err
	}
	if !introduced {
		return nil, ErrPrivateIssueGoneFromHub
	}
	return events, nil
}

// CheckPrivateIssueReturns gives a move preview the refusals that
// ApplyPrivateIssueMoves would give the move.
func CheckPrivateIssueReturns(ctx context.Context, tx *sql.Tx, writer PrivateIssueWriter, toID int64, issues []Issue) error {
	for _, issue := range issues {
		mark, err := loadPrivateMark(ctx, tx, issue.UID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if mark.homeID != toID {
			continue
		}
		if _, err := returningPrivateEvents(ctx, tx, writer, toID, issue.UID, mark); err != nil {
			return err
		}
	}
	return nil
}

// ApplyPrivateIssueMoves updates the marks after a local move. An issue that
// leaves a disconnected shared project becomes private. An issue that returns
// to the shared project it left is published again: whatever the hub did not
// get is recorded once more in that project, after everything the hub said in
// the meantime.
func ApplyPrivateIssueMoves(ctx context.Context, tx *sql.Tx, writer PrivateIssueWriter, toID int64, moves []Event, offlineDepartures map[string]OfflineMoveDeparture) error {
	var toUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, toID).Scan(&toUID); err != nil {
		return err
	}
	var returned, unpublished []Event
	for _, move := range moves {
		issueUID := EventIssueUID(move.IssueUID)
		mark, err := loadPrivateMark(ctx, tx, issueUID)
		if errors.Is(err, sql.ErrNoRows) {
			if _, wasOffline := offlineDepartures[issueUID]; wasOffline {
				continue
			}
			// A subtree can take descendants from other projects along.
			fromUID, _ := StringValue(PayloadMap(jsontext.Value(move.Payload))["from_project_uid"])
			var sharedID int64
			err := tx.QueryRowContext(ctx, `SELECT p.id FROM projects p JOIN meta m ON m.key='`+FederationHeldCursorPrefix+`' || p.uid
 WHERE p.uid=$1 AND NOT EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=p.id)`, fromUID).Scan(&sharedID)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if err := makeIssuePrivate(ctx, tx, writer, sharedID, toID, issueUID, clockOfEvent(move)); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if mark.home != toUID {
			if mark.shared {
				continue
			}
			events, err := privateEventsSince(ctx, tx, writer, mark.homeID, issueUID, mark.since)
			if err != nil {
				return err
			}
			if err := carryPrivateEvents(ctx, tx, writer, toID, events); err != nil {
				return err
			}
			continue
		}
		events, err := returningPrivateEvents(ctx, tx, writer, toID, issueUID, mark)
		if err != nil {
			return err
		}
		returned = append(returned, move)
		unpublished = append(unpublished, events...)
	}
	if len(returned) == 0 {
		return nil
	}
	slices.SortFunc(unpublished, func(a, b Event) int { return cmp.Compare(a.ID, b.ID) })
	for _, event := range unpublished {
		if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE id=$1`, event.ID); err != nil {
			return err
		}
		if err := writer.Record(event); err != nil {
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
 AND (e.id=$3 OR `+FederationEventReferencesMovedIssueSQL("e", writer.Postgres)+`)
 ON CONFLICT(key) DO NOTHING`, toID, issueUID, move.ID); err != nil {
			return fmt.Errorf("keep the return move local: %w", err)
		}
	}
	return nil
}

// localIssueEvents returns an issue's events from this computer that a hub could
// get, other than moves. The condition can bind values from $3 on.
func localIssueEvents(ctx context.Context, tx *sql.Tx, issueUID, origin, condition string, args ...any) ([]Event, error) {
	//nolint:gosec // G202: callers pass fixed fragments; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT e.id,e.uid,e.project_id,e.issue_id,e.issue_uid,e.related_issue_id,e.related_issue_uid,e.type,e.actor,e.payload,e.hlc_physical_ms,e.hlc_counter,e.created_at
 FROM events e WHERE e.issue_uid=$1 AND e.origin_instance_uid=$2 AND e.type<>'issue.moved' AND e.type IN (`+FederationPushEventTypesSQL()+`)`+condition+`
 ORDER BY e.id`, append([]any{issueUID, origin}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("list events of private issue: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var events []Event
	for rows.Next() {
		var event Event
		var createdAt any // PostgreSQL stores text; SQLite's driver parses it.
		if err := rows.Scan(&event.ID, &event.UID, &event.ProjectID, &event.IssueID, &event.IssueUID, &event.RelatedIssueID, &event.RelatedIssueUID, &event.Type, &event.Actor, &event.Payload, &event.HLCPhysicalMS, &event.HLCCounter, &createdAt); err != nil {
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
	return DeleteOfflineMoveMarksForIssue(ctx, exec, issueUID)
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
	return ReplaceOfflineMoveProject(ctx, tx, fromUID, toUID)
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

// PrivateIssueHadRef reports whether ref names one of the given issues, by UID
// or by the short ID it had in the shared project it left. Closing records keep
// such references, and a relay's peer may not see where the issue is now.
func PrivateIssueHadRef(ctx context.Context, tx *sql.Tx, issues map[string]bool, projectUID, ref string) (bool, error) {
	ref = ref[strings.LastIndex(ref, "#")+1:]
	if issues[strings.ToUpper(ref)] {
		return true, nil
	}
	for uid, shared := range issues {
		if !shared {
			continue
		}
		rows, err := tx.QueryContext(ctx, `SELECT payload FROM events WHERE issue_uid=$1 AND type='issue.moved'`, uid)
		if err != nil {
			return false, fmt.Errorf("find former short ID: %w", err)
		}
		found := false
		for rows.Next() {
			var payload string
			if err := rows.Scan(&payload); err != nil {
				_ = rows.Close()
				return false, err
			}
			fields := PayloadMap(jsontext.Value(payload))
			from, _ := StringValue(fields["from_project_uid"])
			short, _ := StringValue(fields["from_short_id"])
			found = found || from == projectUID && short == ref
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil || found {
			return found, err
		}
	}
	return false, nil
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
