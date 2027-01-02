package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
)

func localOrFormerOriginSQL(alias, originParam string) string {
	return `(` + alias + `.origin_instance_uid=` + originParam + ` OR EXISTS(SELECT 1 FROM meta former WHERE former.key='` + FormerInstanceUIDMetaPrefix + `' || ` + alias + `.origin_instance_uid))`
}

func loadInstanceOrigin(ctx context.Context, q MoveQuery) (string, error) {
	var origin string
	err := q.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='instance_uid'`).Scan(&origin)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return origin, err
}

func heldCursorForProject(ctx context.Context, q MoveQuery, projectUID string) (int64, error) {
	var held int64
	err := q.QueryRowContext(ctx, `SELECT CAST(value AS BIGINT) FROM meta WHERE key=$1`, FederationHeldCursorPrefix+projectUID).Scan(&held)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return held, err
}

// projectHasFederationHistory reports whether projectID has an active binding
// or any persisted evidence of earlier federation membership.
func projectHasFederationHistory(ctx context.Context, q MoveQuery, projectID int64, projectUID, origin string) (bool, error) {
	ackPrefix := FederationAcknowledgedEventPrefix + projectUID + "."
	var had bool
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1)
 OR EXISTS(SELECT 1 FROM meta WHERE key=$2 OR key=$3)
 OR EXISTS(SELECT 1 FROM federation_event_provenance WHERE project_uid=$4)
 OR EXISTS(SELECT 1 FROM meta WHERE substr(key,1,length($5))=$5 AND value<>'`+federationPrivateMark+`')
 OR EXISTS(SELECT 1 FROM events e WHERE e.project_id=$1
   AND (e.type IN (`+FederationSnapshotEventTypesSQL()+`) OR NOT `+localOrFormerOriginSQL("e", "$6")+`))`,
		projectID, FederationHeldCursorPrefix+projectUID, FederationRetainedProjectPrefix+projectUID, projectUID, ackPrefix, origin).Scan(&had)
	return had, err
}

func projectLeftFederation(ctx context.Context, q MoveQuery, projectID int64) (bool, error) {
	var projectUID string
	if err := q.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	origin, err := loadInstanceOrigin(ctx, q)
	if err != nil {
		return false, err
	}
	return projectHasFederationHistory(ctx, q, projectID, projectUID, origin)
}

// CheckLeftProjectMove refuses moving tasks into an unbound project that has
// left federation.
func CheckLeftProjectMove(ctx context.Context, q MoveQuery, toID int64) error {
	left, err := projectLeftFederation(ctx, q, toID)
	if err != nil || !left {
		return err
	}
	return errors.Join(ErrFederatedReadOnly, ErrFederatedMoveUnsupported, ErrFederatedMoveIntoLeftProject)
}

// CheckLeftProjectMerge refuses merging any project into an unbound project
// that has left federation.
func CheckLeftProjectMerge(ctx context.Context, q MoveQuery, targetID int64) error {
	left, err := projectLeftFederation(ctx, q, targetID)
	if err != nil || !left {
		return err
	}
	return errors.Join(ErrProjectMergeFederationBinding, ErrProjectMergeLeftFederationTarget)
}

// CheckPreJoinMovesTx runs before every join, rejoin, share, adopt, and
// preflight. It refuses when projectID holds an unacknowledged local move whose
// full path from local creation through never-shared existing projects cannot
// be proven, naming each blocking task and a remediation step that works.
func CheckPreJoinMovesTx(ctx context.Context, tx *sql.Tx, projectID int64, origin string, rejoin, postgres bool) error {
	var projectUID, projectName string
	var projectArchived bool
	if err := tx.QueryRowContext(ctx, `SELECT uid, name, deleted_at IS NOT NULL FROM projects WHERE id=$1`, projectID).Scan(&projectUID, &projectName, &projectArchived); err != nil {
		return err
	}
	if origin == "" {
		var err error
		if origin, err = loadInstanceOrigin(ctx, tx); err != nil {
			return err
		}
	}
	heldCursor, err := heldCursorForProject(ctx, tx, projectUID)
	if err != nil {
		return err
	}
	projectFed, err := projectHasFederationHistory(ctx, tx, projectID, projectUID, origin)
	if err != nil {
		return err
	}
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT e.issue_uid, e.payload,
 COALESCE(i.id,0), COALESCE(i.project_id,0), COALESCE(i.short_id,''), COALESCE(i.title,''),
 COALESCE(ip.uid,''), COALESCE(ip.name,''), i.deleted_at IS NOT NULL, i.recurrence_id IS NOT NULL,
 EXISTS(SELECT 1 FROM meta m WHERE m.key='`+PrivateIssuePrefix+`' || e.issue_uid)
 FROM events e
 LEFT JOIN issues i ON i.uid=e.issue_uid
 LEFT JOIN projects ip ON ip.id=i.project_id
 WHERE e.project_id=$1 AND e.type='issue.moved' AND e.id>$2
   AND NOT EXISTS(SELECT 1 FROM meta m WHERE m.key='`+FederationAcknowledgedEventPrefix+`' || $3 || '.' || e.uid)
   AND NOT EXISTS(SELECT 1 FROM federation_event_provenance p WHERE p.project_uid=$3 AND p.event_uid=e.uid)
 ORDER BY e.id ASC`, projectID, heldCursor, projectUID)
	if err != nil {
		return fmt.Errorf("scan pre-join moves: %w", err)
	}
	type moveCand struct {
		issueUID, payload, shortID, title, issueProjUID, issueProjName string
		issueID, issueProjectID                                        int64
		deleted, hasRecurrence, hasPrivateMark                         bool
	}
	var cands []moveCand
	for rows.Next() {
		var c moveCand
		if err := rows.Scan(&c.issueUID, &c.payload, &c.issueID, &c.issueProjectID, &c.shortID, &c.title,
			&c.issueProjUID, &c.issueProjName, &c.deleted, &c.hasRecurrence, &c.hasPrivateMark); err != nil {
			_ = rows.Close()
			return err
		}
		if isLocalMove(c.payload) {
			cands = append(cands, c)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(cands) == 0 {
		return err
	}

	hasKept, err := HasKeptFederationEvents(ctx, tx, projectID)
	if err != nil {
		return err
	}
	refusal := &PrivateIssuesError{UnclearMove: true}
	seen := map[string]bool{}
	for _, c := range cands {
		if seen[c.issueUID] {
			continue
		}
		// A first-time hub/adopt baseline on a never-federated project replaces
		// local moves with snapshots of live issues currently in projectID.
		// Direct joins (rejoin=true) push raw events, so snapshotless moves
		// would fail on sync and must always be refused.
		if !projectFed && !rejoin {
			if c.issueProjectID != projectID || c.hasPrivateMark {
				continue
			}
			proven, err := isProvenPurelyLocalMovePath(ctx, tx, projectUID, c.issueUID, origin)
			if err != nil {
				return err
			}
			if proven {
				continue
			}
		}
		seen[c.issueUID] = true
		refusal.Count++
		if c.issueID > 0 && ProjectAttributionVisible(ctx, c.issueProjUID) {
			refusal.Issues = append(refusal.Issues, LocallyMovedIssue{
				UID: c.issueUID, ShortID: c.shortID, Title: c.title, ProjectName: c.issueProjName,
			})
		} else if c.issueID == 0 && ProjectAttributionVisible(ctx, projectUID) {
			shortID := c.issueUID
			if len(shortID) > 4 {
				shortID = shortID[len(shortID)-4:]
			}
			refusal.Issues = append(refusal.Issues, LocallyMovedIssue{
				UID: c.issueUID, ShortID: shortID, ProjectName: projectName,
			})
		}
		if err := classifyBlockingIssueRemediationTx(ctx, tx, projectID, projectArchived, hasKept, postgres,
			c.issueID, c.issueUID, c.issueProjectID, c.deleted, c.hasRecurrence, refusal); err != nil {
			return err
		}
	}
	if refusal.Count > 0 {
		return refusal
	}
	return nil
}

// isProvenPurelyLocalMovePath returns true only when issueUID has a local
// creation event and a gap-free chain of local moves ending in projectUID where
// every project along the path still exists (including archived projects) and
// has no federation history.
func isProvenPurelyLocalMovePath(ctx context.Context, tx *sql.Tx, projectUID, issueUID, origin string) (bool, error) {
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT e.type, p.uid, `+localOrFormerOriginSQL("e", "$2")+`, e.payload
 FROM events e JOIN projects p ON p.id=e.project_id
 WHERE e.issue_uid=$1 AND e.type IN ('issue.created','issue.moved')
 ORDER BY e.id ASC`, issueUID, origin)
	if err != nil {
		return false, fmt.Errorf("trace local move path: %w", err)
	}
	type step struct {
		typ, projUID, payload string
		localOrigin           bool
	}
	var steps []step
	for rows.Next() {
		var s step
		if err := rows.Scan(&s.typ, &s.projUID, &s.localOrigin, &s.payload); err != nil {
			_ = rows.Close()
			return false, err
		}
		steps = append(steps, s)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(steps) == 0 {
		return false, err
	}
	if steps[0].typ != "issue.created" || !steps[0].localOrigin {
		return false, nil
	}
	curUID := steps[0].projUID
	visited := []string{curUID}
	for _, s := range steps[1:] {
		if s.typ != "issue.moved" || !s.localOrigin || !isLocalMove(s.payload) {
			return false, nil
		}
		fields := PayloadMap(jsontext.Value(s.payload))
		fromUID, _ := StringValue(fields["from_project_uid"])
		toUID, _ := StringValue(fields["to_project_uid"])
		if fromUID == "" || toUID == "" || fromUID != curUID || toUID != s.projUID {
			return false, nil
		}
		curUID = toUID
		if !slices.Contains(visited, curUID) {
			visited = append(visited, curUID)
		}
	}
	if curUID != projectUID {
		return false, nil
	}
	for _, uid := range visited {
		var pid int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE uid=$1`, uid).Scan(&pid); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		if fed, err := projectHasFederationHistory(ctx, tx, pid, uid, origin); err != nil || fed {
			return false, err
		}
	}
	return true, nil
}

func classifyBlockingIssueRemediationTx(
	ctx context.Context, tx *sql.Tx, projectID int64, projectArchived, hasKept, postgres bool,
	issueID int64, issueUID string, issueProjectID int64, deleted, hasRecurrence bool, refusal *PrivateIssuesError,
) error {
	refusal.HasDeleted = refusal.HasDeleted || deleted
	if issueID == 0 || issueProjectID != projectID || projectArchived || hasKept || hasRecurrence {
		refusal.MoveBlocked = true
	}
	if issueID == 0 {
		return nil
	}
	var externalRoot bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM external_root_bindings WHERE issue_id=$1 AND active=1)`, issueID).Scan(&externalRoot); err != nil {
		return err
	}
	if externalRoot {
		refusal.MoveBlocked = true
		refusal.ExternalRootOwned = true
	}
	if refusal.MoveBlocked {
		return nil
	}
	action, issueKind, parentUID := `json_extract(definition_json,'$.action.kind')`, `json_extract(definition_json,'$.issue.kind')`, `json_extract(definition_json,'$.issue.parent_uid')`
	if postgres {
		action, issueKind, parentUID = `definition_json::jsonb #>> '{action,kind}'`, `definition_json::jsonb #>> '{issue,kind}'`, `definition_json::jsonb #>> '{issue,parent_uid}'`
	}
	var cronPinned bool
	//nolint:gosec // G202: only fixed dialect fragments are concatenated; values are bound.
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM cron_jobs WHERE project_id=$1 AND `+action+`='notify' AND `+issueKind+`='per-run' AND `+parentUID+`=$2)`,
		projectID, issueUID).Scan(&cronPinned); err != nil {
		return err
	}
	refusal.MoveBlocked = refusal.MoveBlocked || cronPinned
	return nil
}

// retireUnclearMoveEventsOnDepartureTx keeps pre-rule snapshotless issue.moved
// events (and their unpublished local follow-up events when the source had no
// federation history) off the hub once the user moves the blocking task out.
func retireUnclearMoveEventsOnDepartureTx(ctx context.Context, tx *sql.Tx, writer PrivateIssueWriter, fromID int64, fromUID string, toID int64, toUID, issueUID string, fromHadFedHistory bool) error {
	if !fromHadFedHistory {
		if proven, err := isProvenPurelyLocalMovePath(ctx, tx, toUID, issueUID, writer.Origin); err != nil || proven {
			return err
		}
	}
	held, err := heldCursorForProject(ctx, tx, fromUID)
	if err != nil {
		return err
	}
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT e.uid, e.payload FROM events e
 WHERE e.project_id=$1 AND e.issue_uid=$2 AND e.type='issue.moved' AND e.id>$3
   AND NOT EXISTS(SELECT 1 FROM meta m WHERE m.key='`+FederationAcknowledgedEventPrefix+`' || $4 || '.' || e.uid)
   AND NOT EXISTS(SELECT 1 FROM federation_event_provenance p WHERE p.project_uid=$4 AND p.event_uid=e.uid)`,
		fromID, issueUID, held, fromUID)
	if err != nil {
		return err
	}
	var moveUIDs []string
	for rows.Next() {
		var uid, payload string
		if err := rows.Scan(&uid, &payload); err != nil {
			_ = rows.Close()
			return err
		}
		if isLocalMove(payload) {
			moveUIDs = append(moveUIDs, uid)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(moveUIDs) == 0 {
		return err
	}
	for _, uid := range moveUIDs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO NOTHING`,
			FederationAcknowledgedEventPrefix+fromUID+"."+uid, federationPrivateMark); err != nil {
			return fmt.Errorf("keep departed snapshotless move local: %w", err)
		}
	}
	if fromHadFedHistory {
		return nil
	}
	unpublished, err := localIssueEvents(ctx, tx, issueUID, writer.Origin, ` AND e.project_id=$3 AND e.id>$4 AND `+FederationUnresolvedEventSQL("e"), fromID, held)
	if err != nil {
		return err
	}
	return carryPrivateEvents(ctx, tx, writer, toID, unpublished)
}
