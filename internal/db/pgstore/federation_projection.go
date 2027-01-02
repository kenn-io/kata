package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/db/mcpevent"
	"go.kenn.io/kata/internal/shortid"
)

// EnableProjectFederation writes a replay baseline and binds a local project as a hub.
func (s *Store) EnableProjectFederation(
	ctx context.Context,
	projectID int64,
	actor string,
) (db.FederationBinding, error) {
	var output db.FederationBinding
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		output = db.FederationBinding{}
		var err error
		output, err = s.enableProjectFederationTx(ctx, tx, projectID, actor)
		return err
	})
	return output, err
}

func (s *Store) enableProjectFederationTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	actor string,
) (db.FederationBinding, error) {
	project, err := scanProject(tx.QueryRowContext(ctx,
		projectSelect+` WHERE id=$1 AND deleted_at IS NULL FOR UPDATE`, projectID))
	if err != nil {
		return db.FederationBinding{}, err
	}
	existing, err := scanFederationBinding(tx.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id=$1 FOR UPDATE`, projectID))
	if err == nil {
		if existing.Role != db.FederationRoleHub {
			return db.FederationBinding{}, fmt.Errorf("project %d already has %q federation binding", projectID, existing.Role)
		}
		if existing.Enabled {
			projectIDs, err := federationBindingGroupProjectIDs(ctx, tx, existing)
			if err != nil {
				return db.FederationBinding{}, err
			}
			m := newFederatedLinkGroupMaterialization(projectIDs, 0)
			if err := reconcileFederatedLinkGroup(ctx, tx, m, nil); err != nil {
				return db.FederationBinding{}, err
			}
		}
		return existing, nil
	}
	if !errors.Is(err, db.ErrNotFound) {
		return db.FederationBinding{}, err
	}
	if err := db.PreparePrivateIssuesForShare(ctx, tx, project.ID, false, s.privateIssueWriter(ctx, tx)); err != nil {
		return db.FederationBinding{}, mapSQLError(err, nil)
	}
	enableEvent, err := s.insertFederationBaselineEventsTx(ctx, tx, project, actor)
	if err != nil {
		return db.FederationBinding{}, err
	}
	pullCursor := max(enableEvent.ID-1, 0)
	if _, err := tx.ExecContext(ctx, `INSERT INTO federation_bindings(
project_id,role,hub_url,hub_project_id,hub_project_uid,
replay_horizon_event_id,pull_cursor_event_id,enabled
) VALUES($1,$2,'',0,$3,$4,$5,1)`, project.ID, string(db.FederationRoleHub),
		project.UID, enableEvent.ID, pullCursor); err != nil {
		return db.FederationBinding{}, mapSQLError(err, nil)
	}
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id=$1`, project.ID))
	if err != nil {
		return db.FederationBinding{}, err
	}
	if err := reconcileFederationBindingTransitionLinks(ctx, tx, nil, binding); err != nil {
		return db.FederationBinding{}, err
	}
	return binding, nil
}

// RefreshProjectFederationBaseline writes a new baseline for an enabled hub binding.
func (s *Store) RefreshProjectFederationBaseline(
	ctx context.Context,
	projectID int64,
	actor string,
) (db.FederationBinding, bool, error) {
	var output db.FederationBinding
	changed := false
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		output = db.FederationBinding{}
		changed = false
		project, err := scanProject(tx.QueryRowContext(ctx,
			projectSelect+` WHERE id=$1 AND deleted_at IS NULL FOR UPDATE`, projectID))
		if err != nil {
			return err
		}
		existing, err := scanFederationBinding(tx.QueryRowContext(ctx,
			federationBindingSelect+` WHERE project_id=$1 FOR UPDATE`, projectID))
		if errors.Is(err, db.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		output = existing
		if existing.Role != db.FederationRoleHub || !existing.Enabled {
			return nil
		}
		enableEvent, err := s.insertFederationBaselineEventsTx(ctx, tx, project, actor)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE federation_bindings SET
replay_horizon_event_id=$1,pull_cursor_event_id=$2,
updated_at=to_char(now() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
WHERE project_id=$3`, enableEvent.ID, enableEvent.ID-1, project.ID); err != nil {
			return mapSQLError(err, nil)
		}
		output, err = scanFederationBinding(tx.QueryRowContext(ctx,
			federationBindingSelect+` WHERE project_id=$1`, projectID))
		changed = err == nil
		return err
	})
	return output, changed, err
}

// LocallyMovedIssues lists issues that syncing leaves in another local project.
func (s *Store) LocallyMovedIssues(ctx context.Context, projectID int64) ([]db.LocallyMovedIssue, error) {
	tx, err := s.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = tx.Rollback() }()
	issues, err := db.ListLocallyMovedIssues(ctx, tx, projectID)
	return issues, mapSQLError(err, nil)
}

// CheckOfflineMoves verifies that projectID does not hold tasks moved in while
// disconnected, recovers proven pre-marker returns, and clears blocking relay
// outbox rows on already-connected bridges so disconnect succeeds.
func (s *Store) CheckOfflineMoves(ctx context.Context, projectID int64) error {
	var checkErr error
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		checkErr = nil
		var connected bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1)`, projectID).Scan(&connected); err != nil {
			return mapSQLError(err, nil)
		}
		err := db.CheckOfflineMovesTx(ctx, tx, projectID, s.privateIssueWriter(ctx, tx), !connected, connected, true)
		if err != nil && !errors.Is(err, db.ErrPrivateIssues) {
			return mapSQLError(err, nil)
		}
		checkErr = err
		return nil
	})
	if err != nil {
		return err
	}
	return checkErr
}

// LeaveFederationReplica detaches a spoke while preserving its materialized project state.
func (s *Store) LeaveFederationReplica(ctx context.Context, projectID int64) (db.LeaveFederationResult, error) {
	return s.leaveFederationReplica(ctx, projectID, false)
}

// DetachRelayReplicaLocally is LeaveFederationReplica for a relay whose hub
// is gone: it discards the binding's undeliverable hop state instead of
// waiting for delivery. See db.RelayLocalDetacher.
func (s *Store) DetachRelayReplicaLocally(ctx context.Context, projectID int64) (db.LeaveFederationResult, error) {
	return s.leaveFederationReplica(ctx, projectID, true)
}

func (s *Store) leaveFederationReplica(ctx context.Context, projectID int64, discardRelay bool) (db.LeaveFederationResult, error) {
	var output db.LeaveFederationResult
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		output = db.LeaveFederationResult{}
		project, err := scanProject(tx.QueryRowContext(ctx,
			projectSelect+` WHERE id=$1 FOR UPDATE`, projectID))
		if err != nil {
			return err
		}
		output = db.LeaveFederationResult{ProjectID: project.ID, ProjectUID: project.UID}
		binding, err := scanFederationBinding(tx.QueryRowContext(ctx,
			federationBindingSelect+` WHERE project_id=$1 FOR UPDATE`, projectID))
		if errors.Is(err, db.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if binding.Role != db.FederationRoleSpoke {
			return db.ErrFederationNotSpoke
		}
		if discardRelay {
			err = s.discardRelayHopStateTx(ctx, tx, projectID, binding.RelayConfig)
		} else {
			err = s.validateRelayLifecycleTx(ctx, tx, projectID, true)
			if err == nil && binding.RelayConfig != nil {
				err = deleteRelayBindingStateTx(ctx, tx, binding.RelayConfig.BindingUID)
			}
		}
		if err != nil {
			return err
		}
		if err := feddb.ClearDisplacedRelayReceipts(ctx, tx, project.UID); err != nil {
			return err
		}
		if err := feddb.ClearFederationProjectIdentityDependencies(ctx, tx, project.UID); err != nil {
			return mapSQLError(err, nil)
		}
		if err := db.RetainFederationHeldCursor(ctx, tx, projectID, project.UID, s.InstanceUID()); err != nil {
			return mapSQLError(err, nil)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, db.FederationLeaveFencePrefix+project.UID); err != nil {
			return err
		}
		for _, query := range []string{
			`DELETE FROM federation_quarantine WHERE project_id=$1`,
			`DELETE FROM federation_sync_status WHERE project_id=$1`,
			`DELETE FROM federation_bindings WHERE project_id=$1`,
			`DELETE FROM pending_claim_requests WHERE project_id=$1`,
			`DELETE FROM issue_claims WHERE project_id=$1`,
		} {
			if _, err := tx.ExecContext(ctx, query, projectID); err != nil {
				return mapSQLError(err, nil)
			}
		}
		if err := reconcileFederationBindingTransitionLinks(
			ctx, tx, &binding, db.FederationBinding{},
		); err != nil {
			return err
		}
		output.Role = db.FederationRoleSpoke
		return nil
	})
	return output, err
}

func (s *Store) insertFederationBaselineEventsTx(
	ctx context.Context,
	tx *sql.Tx,
	project db.Project,
	actor string,
) (db.Event, error) {
	payload, err := json.Marshal(struct {
		ProjectUID  string      `json:"project_uid"`
		ProjectName string      `json:"project_name"`
		Metadata    db.JSONBlob `json:"metadata"`
	}{ProjectUID: project.UID, ProjectName: project.Name, Metadata: project.Metadata})
	if err != nil {
		return db.Event{}, fmt.Errorf("marshal federation enable payload: %w", err)
	}
	enable := eventInsert{
		ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
		Type: "project.federation_enabled", Actor: actor, Payload: string(payload),
	}
	if feddb.RelayStateCapture(ctx) {
		clock, ok, err := feddb.RelayCaptureProjectClock(ctx, tx, project.ID)
		if err != nil {
			return db.Event{}, err
		}
		if ok {
			enable.HLC = &clock
		}
	}
	enableEvent, err := s.insertEventTx(ctx, tx, enable)
	if err != nil {
		return db.Event{}, err
	}
	boundary := db.EventHLCTimestamp{
		PhysicalMS: enableEvent.HLCPhysicalMS,
		Counter:    enableEvent.HLCCounter,
	}
	createdAt := formatStoredTime(enableEvent.CreatedAt)
	issues, err := federationIssuesForSnapshot(ctx, tx, project.ID)
	if err != nil {
		return db.Event{}, err
	}
	var omitted feddb.RelayOmittedIssueClocks
	var issueClocks map[string]db.EventHLCTimestamp
	if feddb.RelayStateCapture(ctx) {
		omitted, err = relayOmittedIssueClocksTx(ctx, tx, project.ID)
	} else {
		issueClocks, err = feddb.BaselineIssueClocks(ctx, tx, project.ID, s.instanceUID, issues)
	}
	if err != nil {
		return db.Event{}, err
	}
	var (
		baselineCloses        []db.AdoptionClose
		effectiveCloseByIssue map[string]string
	)
	if !feddb.RelayStateCapture(ctx) {
		baselineCloses, effectiveCloseByIssue, err = db.BaselineEffectiveCloses(ctx, tx, project.ID, issues, true)
		if err != nil {
			return db.Event{}, err
		}
	}
	for _, issue := range issues {
		issueClock := issueClocks[issue.UID]
		if feddb.RelayStateCapture(ctx) {
			if issueClock, err = feddb.RelayCaptureIssueClock(ctx, tx, project.ID, issue, omitted); err != nil {
				return db.Event{}, err
			}
		}
		snapshot, err := federationIssueSnapshotPayload(ctx, tx, issue)
		if err != nil {
			return db.Event{}, err
		}
		if !feddb.RelayStateCapture(ctx) && issue.Status == "closed" {
			if closeUID := effectiveCloseByIssue[issue.UID]; closeUID != "" {
				if snapshot, err = db.WithBaselineEffectiveClose(snapshot, closeUID); err != nil {
					return db.Event{}, err
				}
			}
		}
		issueUID := issue.UID
		if _, err := s.insertEventTx(ctx, tx, eventInsert{
			ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
			IssueID: &issue.ID, IssueUID: &issueUID, Type: "issue.snapshot",
			Actor: actor, Payload: snapshot, HLC: &issueClock, CreatedAt: createdAt,
		}); err != nil {
			return db.Event{}, err
		}
	}
	for _, closeEvent := range baselineCloses {
		payload, err := closeEvent.HistoryPayload()
		if err != nil {
			return db.Event{}, err
		}
		if _, err := s.insertEventTx(ctx, tx, eventInsert{
			ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
			IssueID: &closeEvent.IssueID, IssueUID: &closeEvent.IssueUID,
			Type: "issue.close_history", Actor: actor, Payload: payload,
			HLC: &boundary, CreatedAt: createdAt, SkipRelay: true,
		}); err != nil {
			return db.Event{}, err
		}
	}
	cron, err := crondb.CronDefinitionSnapshots(ctx, tx, project)
	if err != nil {
		return db.Event{}, err
	}
	for _, event := range cron {
		if _, err := s.insertEventTx(ctx, tx, eventInsert{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Type: event.Type, Actor: actor, Payload: event.Payload, HLC: &boundary, CreatedAt: createdAt}); err != nil {
			return db.Event{}, err
		}
	}
	return enableEvent, nil
}

func federationIssuesForSnapshot(ctx context.Context, tx *sql.Tx, projectID int64) ([]db.Issue, error) {
	rows, err := tx.QueryContext(ctx, issueSelect+` WHERE i.project_id=$1 ORDER BY i.id ASC`, projectID)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	var output []db.Issue
	for rows.Next() {
		issue, err := scanIssue(ctx, rows)
		if err != nil {
			return nil, err
		}
		output = append(output, issue)
	}
	return output, mapSQLError(rows.Err(), nil)
}

func federationIssueSnapshotPayload(ctx context.Context, tx *sql.Tx, issue db.Issue) (string, error) {
	return federationIssueSnapshotPayloadWithLinks(ctx, tx, issue, false)
}

func federationAdoptionIssueSnapshotPayload(ctx context.Context, tx *sql.Tx, issue db.Issue) (string, error) {
	return federationIssueSnapshotPayloadWithLinks(ctx, tx, issue, true)
}

func federationIssueSnapshotPayloadWithLinks(ctx context.Context, tx *sql.Tx, issue db.Issue, includeSameProjectIncoming bool) (string, error) {
	labels, err := federationIssueLabels(ctx, tx, issue.ID)
	if err != nil {
		return "", err
	}
	links, err := federationIssueLinks(ctx, tx, issue.ID, includeSameProjectIncoming)
	if err != nil {
		return "", err
	}
	comments, err := federationIssueComments(ctx, tx, issue.ID)
	if err != nil {
		return "", err
	}
	recurrenceUID, err := federationIssueRecurrenceUID(ctx, tx, issue.RecurrenceID)
	if err != nil {
		return "", err
	}
	occurrenceKey := ""
	if issue.OccurrenceKey != nil {
		occurrenceKey = *issue.OccurrenceKey
	}
	payload, err := json.Marshal(db.IssueDocumentPayload{
		UID: issue.UID, ShortID: issue.ShortID, Title: issue.Title, Body: issue.Body,
		Author: issue.Author, Owner: issue.Owner, AssignmentExpiresOn: optionalStoredTime(issue.AssignmentExpiresOn), Priority: issue.Priority, Status: issue.Status,
		ClosedReason: issue.ClosedReason, ClosedAt: optionalStoredTime(issue.ClosedAt),
		DeletedAt: optionalStoredTime(issue.DeletedAt), Metadata: jsontext.Value(issue.Metadata),
		Labels: labels, Links: links, Comments: comments,
		CreatedAt: formatStoredTime(issue.CreatedAt), UpdatedAt: formatStoredTime(issue.UpdatedAt),
		Revision: issue.Revision, RecurrenceUID: recurrenceUID, OccurrenceKey: occurrenceKey,
	})
	if err != nil {
		return "", fmt.Errorf("marshal federation issue snapshot: %w", err)
	}
	return string(payload), nil
}

func optionalStoredTime(value *time.Time) *string {
	if value == nil {
		return nil
	}
	formatted := formatStoredTime(*value)
	return &formatted
}

func federationIssueLabels(ctx context.Context, tx *sql.Tx, issueID int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT label FROM issue_labels WHERE issue_id=$1 ORDER BY label ASC`, issueID)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	var output []string
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			return nil, mapSQLError(err, nil)
		}
		output = append(output, label)
	}
	return output, mapSQLError(rows.Err(), nil)
}

func federationIssueLinks(ctx context.Context, tx *sql.Tx, issueID int64, includeSameProjectIncoming bool) ([]db.IssueDocumentLink, error) {
	// For adoption and repeated-adoption comparison snapshots, include incoming
	// same-project blocks and related links so a new or newer issue carries
	// links pointing to it from an unchanged peer. Move snapshots keep incoming
	// links cross-project-only so a stale link authored by another user is not
	// embedded without historical proof on the moved issue.
	incomingFilter := `peer.project_id<>(SELECT project_id FROM issues WHERE id=$1)`
	if includeSameProjectIncoming {
		incomingFilter = `(l.type IN ('blocks','related') OR ` + incomingFilter + `)`
	}
	//nolint:gosec // Only a fixed SQL predicate is selected; issueID stays bound.
	rows, err := tx.QueryContext(ctx, `SELECT l.type,peer.short_id,peer.uid,FALSE,l.author,l.created_at
FROM links l JOIN issues peer ON peer.id=l.to_issue_id WHERE l.from_issue_id=$1
UNION ALL
SELECT l.type,peer.short_id,peer.uid,CASE WHEN l.type='related' THEN FALSE ELSE TRUE END,l.author,l.created_at
FROM links l JOIN issues peer ON peer.id=l.from_issue_id WHERE l.to_issue_id=$1
AND `+incomingFilter+`
ORDER BY 1 ASC,3 ASC,4 ASC`, issueID)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	var output []db.IssueDocumentLink
	for rows.Next() {
		var link db.IssueDocumentLink
		if err := rows.Scan(&link.Type, &link.ToShortID, &link.ToIssueUID, &link.Incoming, &link.Author, &link.CreatedAt); err != nil {
			return nil, mapSQLError(err, nil)
		}
		output = append(output, link)
	}
	return output, mapSQLError(rows.Err(), nil)
}

func federationIssueComments(
	ctx context.Context,
	tx *sql.Tx,
	issueID int64,
) ([]db.IssueDocumentComment, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT uid,author,body,created_at,teammate,reply_to_uid,reply_kind,edited_at FROM comments WHERE issue_id=$1 ORDER BY id ASC`, issueID)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	var output []db.IssueDocumentComment
	for rows.Next() {
		var comment db.IssueDocumentComment
		var teammate, replyTo, replyKind, editedAt sql.NullString
		if err := rows.Scan(&comment.CommentUID, &comment.Author, &comment.Body, &comment.CreatedAt, &teammate, &replyTo, &replyKind, &editedAt); err != nil {
			return nil, mapSQLError(err, nil)
		}
		comment.Teammate = teammate.String
		comment.ReplyToUID, comment.ReplyKind, comment.EditedAt = replyTo.String, replyKind.String, editedAt.String
		output = append(output, comment)
	}
	if err := rows.Err(); err != nil {
		return nil, mapSQLError(err, nil)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := db.SnapshotCommentDisplays(ctx, tx.QueryContext, issueID, dollarPlaceholder, output); err != nil {
		return nil, err
	}
	return output, nil
}

func federationIssueRecurrenceUID(ctx context.Context, tx *sql.Tx, recurrenceID *int64) (string, error) {
	if recurrenceID == nil {
		return "", nil
	}
	var recurrenceUID string
	if err := tx.QueryRowContext(ctx,
		`SELECT uid FROM recurrences WHERE id=$1`, *recurrenceID).Scan(&recurrenceUID); err != nil {
		return "", mapSQLError(err, nil)
	}
	return recurrenceUID, nil
}

// MaterializeFederatedProject rebuilds one project's read model from portable events.
func (s *Store) MaterializeFederatedProject(ctx context.Context, projectID int64) error {
	return s.materializeFederatedProjectAfter(ctx, projectID, nil)
}

var errNeedsExclusiveOwnershipLock = errors.New("federation materialization requires exclusive project access lock")

type pgSharedProjectAccessLockKey struct{}

func pgWithSharedProjectAccessLock(ctx context.Context) context.Context {
	return context.WithValue(ctx, pgSharedProjectAccessLockKey{}, true)
}

func pgHasSharedProjectAccessLock(ctx context.Context) bool {
	held, _ := ctx.Value(pgSharedProjectAccessLockKey{}).(bool)
	return held
}

func withProjectAccessFence(ctx context.Context, exclusive bool) context.Context {
	original := ctx
	return db.WithTransactionFence(original, func(fenceCtx context.Context, tx db.Transaction) error {
		if exclusive {
			if err := lockProjectAccessExclusive(fenceCtx, tx); err != nil {
				return err
			}
		} else if err := lockProjectAccess(fenceCtx, tx); err != nil {
			return err
		}
		return db.ApplyTransactionFence(original, tx)
	})
}

// MaterializeFederatedEvents reconciles only the issues or cron definitions
// touched by eventUIDs, preserving ownership locking and displacement resets
// while avoiding full project rebuilds for ordinary pulls, moves, and claims.
func (s *Store) MaterializeFederatedEvents(ctx context.Context, projectID int64, eventUIDs []string) error {
	if len(eventUIDs) == 0 {
		return nil
	}
	original := ctx
	run := func(exclusive bool) error {
		runCtx := withProjectAccessFence(original, exclusive)
		var resets *db.FederationMoveResetCapture
		err := s.withSerializableTx(runCtx, func(tx *sql.Tx) error {
			var applyCtx context.Context
			applyCtx, resets = db.WithFederationMoveResetCapture(runCtx)
			if !exclusive {
				applyCtx = pgWithSharedProjectAccessLock(applyCtx)
			}
			events, err := eventsByUIDsAnyProject(applyCtx, tx, eventUIDs)
			if errors.Is(err, db.ErrNotFound) {
				if !exclusive {
					return errNeedsExclusiveOwnershipLock
				}
				if err := s.materializeFederatedProjectTx(applyCtx, tx, projectID, true, nil, nil); err != nil {
					return err
				}
			} else if err != nil {
				return err
			} else {
				var issueScope []string
				seen := map[string]struct{}{}
				linksAffected := false
				cronAffected := false
				full := false
				for _, ev := range events {
					if ev.Type == "issue.moved" && !exclusive {
						return errNeedsExclusiveOwnershipLock
					}
					if db.EventRequiredFeatures(ev.Type) == db.CronEventFeature {
						cronAffected = true
						continue
					}
					uid := db.EventIssueUID(ev.IssueUID)
					if uid == "" || strings.HasPrefix(ev.Type, "project.") {
						full = true
						break
					}
					if _, ok := seen[uid]; !ok {
						seen[uid] = struct{}{}
						issueScope = append(issueScope, uid)
					}
					linksAffected = linksAffected || feddb.FederationEventAffectsLinks(ev.Type)
				}
				switch {
				case full || (len(issueScope) == 0 && !cronAffected):
					if !exclusive {
						return errNeedsExclusiveOwnershipLock
					}
					if err := s.materializeFederatedProjectTx(applyCtx, tx, projectID, true, nil, nil); err != nil {
						return err
					}
				case len(issueScope) == 0 && cronAffected:
					if err := s.materializeCronPullOnlyTx(applyCtx, tx, projectID, events); err != nil {
						return err
					}
				default:
					if err := s.materializeFederatedProjectScopedTx(applyCtx, tx, projectID, federatedMaterializeOptions{
						issueScope:     issueScope,
						batchEvents:    feddb.FoldEventsFromDBEvents(events),
						reconcileLinks: linksAffected,
						reconcileCron:  cronAffected,
					}); err != nil {
						return err
					}
				}
			}
			if err := feddb.RecordFederationCurrentProjectResets(applyCtx, tx, feddb.FederationPulledEventUIDs(applyCtx), func(project db.Project) (int64, error) {
				event, err := s.insertEventTx(applyCtx, tx, eventInsert{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Type: db.ProjectScopeResetEventType, Actor: "system", Payload: "{}", SkipRelay: true})
				return event.ID, err
			}); err != nil {
				return err
			}
			return mcpevent.RecordMCPEventsRematch(applyCtx, tx, eventUIDs)
		})
		if err == nil && resets != nil {
			feddb.CommitFederationMoveResets(original, resets.Resets)
		}
		return err
	}
	err := run(false)
	if errors.Is(err, errNeedsExclusiveOwnershipLock) {
		return run(true)
	}
	return err
}

func (s *Store) materializeCronOnlyTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	validator *crondb.CronReplayValidator,
) error {
	if err := crondb.LockCronProject(ctx, tx, projectID); err != nil {
		return err
	}
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id=$1 FOR UPDATE`, projectID))
	if err != nil {
		return err
	}
	events, err := federationCronFoldEvents(ctx, tx, projectID)
	if err != nil {
		return err
	}
	for _, event := range events {
		if err := db.ValidateFederationEntries(event.Type, event.UID, event.Payload); err != nil {
			return err
		}
	}
	if validator == nil {
		validator = crondb.NewCronReplayValidator(tx, true)
	}
	return crondb.MaterializeCronDefinitions(ctx, tx, projectID, binding.HubProjectUID, db.FoldEvents(events), validator)
}

func (s *Store) materializeCronPullOnlyTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	pulled []db.Event,
) error {
	if err := crondb.LockCronProject(ctx, tx, projectID); err != nil {
		return err
	}
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id=$1 FOR UPDATE`, projectID))
	if err != nil {
		return err
	}
	runUIDs := []string{}
	for _, ev := range pulled {
		if ev.Type == "cron.run.observed" || ev.Type == "cron.run.snapshot" {
			var body struct {
				UID string `json:"uid"`
			}
			if err := json.Unmarshal([]byte(ev.Payload), &body); err != nil {
				return err
			}
			runUIDs = append(runUIDs, body.UID)
		}
	}
	events, err := federationCronPullFoldEvents(ctx, tx, projectID, runUIDs)
	if err != nil {
		return err
	}
	for _, event := range events {
		if err := db.ValidateFederationEntries(event.Type, event.UID, event.Payload); err != nil {
			return err
		}
	}
	return crondb.MaterializeCronDefinitions(ctx, tx, projectID, binding.HubProjectUID, db.FoldEvents(events), crondb.NewCronReplayValidator(tx, true))
}

// materializeFederatedProjectAfter runs before in the transaction that then
// rebuilds the project, so a change to the event log and the rows built from
// it commit together.
func (s *Store) materializeFederatedProjectAfter(ctx context.Context, projectID int64, before func(context.Context, *sql.Tx) error) error {
	// Ownership can change while retained history is folded. Take the policy
	// writer lock before request fences or project rows to avoid lock upgrades.
	ctx = withProjectAccessFence(ctx, true)
	var resets *db.FederationMoveResetCapture
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		var applyCtx context.Context
		applyCtx, resets = db.WithFederationMoveResetCapture(ctx)
		if before != nil {
			if err := before(applyCtx, tx); err != nil {
				return err
			}
		}
		if err := s.materializeFederatedProjectTx(applyCtx, tx, projectID, true, nil, nil); err != nil {
			return err
		}
		if err := feddb.RecordFederationCurrentProjectResets(applyCtx, tx, feddb.FederationPulledEventUIDs(applyCtx), func(project db.Project) (int64, error) {
			event, err := s.insertEventTx(applyCtx, tx, eventInsert{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Type: db.ProjectScopeResetEventType, Actor: "system", Payload: "{}", SkipRelay: true})
			return event.ID, err
		}); err != nil {
			return err
		}
		return mcpevent.RecordMCPEventsRematch(applyCtx, tx, feddb.FederationPulledEventUIDs(applyCtx))
	})
	if err == nil && resets != nil {
		feddb.CommitFederationMoveResets(ctx, resets.Resets)
	}
	return err
}

// federatedMaterialization names everything one materialization pass operates
// on. Before it existed, five reconcile steps each rediscovered these facts
// from SQL — and because federationBindingGroupProjectIDs returns the current
// project as a member of its own group, the current project's whole event log
// was read and folded twice per pass.
//
// events caches RAW events, never a merged db.FoldProjection: db.FoldEvents
// resolves conflicts across its entire input by HLC order, so folding per
// project and merging is not equivalent to folding the concatenation. The
// current project's cache entry is its complete stream; group-only entries
// retain the existing link-affecting event filter because links are their sole
// consumer.
type federatedMaterialization struct {
	projectID       int64
	binding         db.FederationBinding
	groupProjectIDs []int64
	issueScope      []string
	events          map[int64][]db.FoldEvent
	existingIssues  map[string]federatedIssueRow
	bumpedRevisions map[int64]struct{}
	observeFold     func(projectID int64)
}

func (m *federatedMaterialization) markRevisionBumped(issueID int64) {
	if m.bumpedRevisions == nil {
		m.bumpedRevisions = map[int64]struct{}{}
	}
	m.bumpedRevisions[issueID] = struct{}{}
}

func (m *federatedMaterialization) bumpUnbumpedRevisionsTx(ctx context.Context, tx *sql.Tx, issueIDs []int64) error {
	if len(issueIDs) == 0 {
		return nil
	}
	var toBump []int64
	for _, id := range issueIDs {
		if _, already := m.bumpedRevisions[id]; already {
			continue
		}
		toBump = append(toBump, id)
	}
	if len(toBump) == 0 {
		return nil
	}
	if err := bumpIssueRevisionsTx(ctx, tx, toBump); err != nil {
		return err
	}
	for _, id := range toBump {
		m.markRevisionBumped(id)
	}
	return nil
}

func (m *federatedMaterialization) foldEvents(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
) ([]db.FoldEvent, error) {
	if cached, ok := m.events[projectID]; ok {
		return cached, nil
	}
	if m.observeFold != nil {
		m.observeFold(projectID)
	}
	events, err := federationFoldEvents(ctx, tx, projectID)
	if err != nil {
		return nil, err
	}
	m.events[projectID] = events
	return events, nil
}

type deferredScopedLinkDest struct {
	projectID int64
	m         *federatedMaterialization
	issueIDs  map[string]int64
	scope     []string
}

// federatedMaterializeOptions configures a single scoped or full-project
// federated materialization pass.
type federatedMaterializeOptions struct {
	// issueScope limits reconciliation to the listed issue UIDs; empty runs a
	// full project rebuild.
	issueScope          []string
	extraLinkScope      []string
	extraParentChildren []string
	batchEvents         []db.FoldEvent
	reconcileLinks      bool
	reconcileCron       bool
	acceptedEventUIDs   []string
	validator           *crondb.CronReplayValidator
	deferLinksTo        *[]deferredScopedLinkDest
	bumpedRevisions     map[int64]struct{}
}

// materializeFederatedProjectTx rebuilds the project's projection from its
// event log. reconcileLinks controls the binding-group link pass, whose cost
// scales with every federated project in the group rather than with this
// project; callers that know their events cannot affect link state pass false.
func (s *Store) materializeFederatedProjectTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	reconcileLinks bool,
	acceptedEventUIDs []string,
	validator *crondb.CronReplayValidator,
) error {
	return s.materializeFederatedProjectScopedTx(ctx, tx, projectID, federatedMaterializeOptions{
		reconcileLinks:    reconcileLinks,
		acceptedEventUIDs: acceptedEventUIDs,
		validator:         validator,
	})
}

// materializeFederatedProjectScopedTx reconciles either the complete project
// (when opts.issueScope is empty) or only the listed issue UIDs, including move
// rehoming and destination reconciliation scoped to the moved subjects.
func (s *Store) materializeFederatedProjectScopedTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	opts federatedMaterializeOptions,
) error {
	if err := crondb.LockCronProject(ctx, tx, projectID); err != nil {
		return err
	}
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id=$1 FOR UPDATE`, projectID))
	if err != nil {
		return err
	}
	bumpedRevisions := opts.bumpedRevisions
	if bumpedRevisions == nil {
		bumpedRevisions = map[int64]struct{}{}
	}
	m := &federatedMaterialization{
		projectID:       projectID,
		binding:         binding,
		issueScope:      opts.issueScope,
		events:          map[int64][]db.FoldEvent{},
		bumpedRevisions: bumpedRevisions,
		observeFold:     s.federationFoldObserver,
	}
	var events []db.FoldEvent
	if len(opts.issueScope) == 0 {
		events, err = m.foldEvents(ctx, tx, projectID)
	} else {
		events, err = federationFoldEventsForIssues(ctx, tx, projectID, opts.issueScope)
	}
	if err != nil {
		return err
	}
	if len(opts.issueScope) > 0 && opts.reconcileCron {
		events = slices.DeleteFunc(events, func(event db.FoldEvent) bool {
			return db.EventRequiredFeatures(event.Type) == db.CronEventFeature
		})
		cronEvents, err := federationCronFoldEvents(ctx, tx, projectID)
		if err != nil {
			return err
		}
		events = append(events, cronEvents...)
	}
	for _, event := range events {
		if err := db.ValidateFederationEntries(event.Type, event.UID, event.Payload); err != nil {
			return err
		}
	}
	// A snapshot relocation brings the holding project's history for the
	// issue into the fold, so the issue keeps its spoke-local discussion.
	projection := db.FoldEvents(events)
	moved := db.IndexFederatedMoveEvents(events)
	decisions, destinations, err := db.PlanFederatedMovedIssues(ctx, tx, moved, projection, projectID)
	if err != nil {
		return err
	}
	folded, added, err := db.AppendFederatedRelocationHistory(events, decisions, func(sourceID int64, uids []string) ([]db.FoldEvent, error) {
		return federationFoldEventsForIssues(ctx, tx, sourceID, uids)
	})
	if err != nil {
		return err
	}
	if added {
		// The added history covers only issues already being relocated, so one
		// more plan settles the fold.
		events = folded
		projection = db.FoldEvents(folded)
		moved = db.IndexFederatedMoveEvents(folded)
		decisions, destinations, err = db.PlanFederatedMovedIssues(ctx, tx, moved, projection, projectID)
		if err != nil {
			return err
		}
	}
	var deferredLinks []deferredScopedLinkDest
	if decisionsNeedMoveApply(projectID, decisions, destinations) {
		if pgHasSharedProjectAccessLock(ctx) {
			return errNeedsExclusiveOwnershipLock
		}
		opts.reconcileLinks = true
		err = db.RehomeFederatedMovedIssues(ctx, tx, moved, projection, decisions, func(pid int64, issue db.FoldIssue) (string, error) {
			return resolveFederatedIssueShortID(ctx, tx, pid, issue, federatedIssueRow{}, false)
		}, func(id, source, target int64) error {
			if err := lockAndRejectFreshExternalRootClaimsForIssueTx(ctx, tx, id, time.Now().UTC().Add(-db.ExternalRootClaimStaleAfter)); err != nil {
				return err
			}
			if err := rejectIssueMoveExternalRootIssueSyncTx(ctx, tx, id, source, target); err != nil {
				return err
			}
			// A pulled move obeys the same publication recovery limits as a local move.
			if err := publications.EnsureNoPending(ctx, tx, source, id); err != nil {
				return err
			}
			if err := publications.EnsureReplayedMoveAllowed(ctx, tx, id, source, target); err != nil {
				return err
			}
			collisions, err := issueMoveImportMappingCollisionsTx(ctx, tx, id, source, target)
			if err != nil {
				return err
			}
			if len(collisions) > 0 {
				return &db.ProjectMergeImportMappingCollisionError{Mappings: collisions}
			}
			var issueUID string
			if err := tx.QueryRowContext(ctx, `SELECT uid FROM issues WHERE id=$1`, id).Scan(&issueUID); err != nil {
				return err
			}
			return crondb.CheckNativeRecurringParentMove(ctx, tx, true, source, issueUID)
		}, func(issueUID, targetProjectUID string) error {
			if err := bumpProjectAccess(ctx, tx); err != nil {
				return err
			}
			return rebindIssueEmbeddingArtifactsTx(ctx, tx, issueUID, targetProjectUID)
		}, func(projectID int64, issue db.FoldIssue, projection db.FoldProjection) error {
			view := projection
			view.Issues = map[string]db.FoldIssue{issue.UID: issue}
			view.Comments = maps.Clone(projection.Comments)
			view.Labels = maps.Clone(projection.Labels)
			db.RestrictFoldProject(&view, issue.ProjectUID)
			rows, err := federatedIssueRowsByUID(ctx, tx, projectID, issue.UID)
			if err != nil {
				return err
			}
			sub := &federatedMaterialization{projectID: projectID, existingIssues: rows}
			ids, err := s.reconcileFederatedIssues(ctx, tx, sub, view)
			if err != nil {
				return err
			}
			if err := reconcileFederatedComments(ctx, tx, projectID, ids, view, false, issue.UID); err != nil {
				return err
			}
			return reconcileFederatedLabels(ctx, tx, projectID, ids, view, sub, true, issue.UID)
		}, opts.acceptedEventUIDs, func(project db.Project, reference *db.FederationMovedReference) (int64, error) {
			payload := "{}"
			var issueUID *string
			if reference != nil {
				encoded, err := json.Marshal(reference)
				if err != nil {
					return 0, err
				}
				payload = string(encoded)
				issueUID = &reference.IssueUID
			}
			event, err := s.insertEventTx(ctx, tx, eventInsert{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, IssueUID: issueUID, Type: db.ProjectScopeResetEventType, Actor: "system", Payload: payload, SkipRelay: true})
			return event.ID, err
		})
		if err != nil {
			return err
		}
		if !db.FollowingMovedProjects(ctx) {
			sortedDestinations := slices.Clone(destinations)
			slices.Sort(sortedDestinations)
			for _, pid := range sortedDestinations {
				if pid == projectID {
					continue
				}
				if len(opts.issueScope) == 0 {
					if err := s.materializeFederatedProjectTx(db.WithMovedProjectPass(ctx), tx, pid, true, opts.acceptedEventUIDs, opts.validator); err != nil {
						return err
					}
					continue
				}
				destScope, err := scopedDestinationIssueUIDs(ctx, tx, pid, decisions, projection)
				if err != nil {
					return err
				}
				if len(destScope) == 0 {
					continue
				}
				// Defer destination link reconciliation until after the source
				// project materializes its rows so a single batch that both
				// moves an issue and rotates parent edges validates the final
				// post-batch graph rather than a transient pre-removal state.
				if err := s.materializeFederatedProjectScopedTx(db.WithMovedProjectPass(ctx), tx, pid, federatedMaterializeOptions{
					issueScope:        destScope,
					extraLinkScope:    destScope,
					reconcileLinks:    true,
					acceptedEventUIDs: opts.acceptedEventUIDs,
					validator:         opts.validator,
					deferLinksTo:      &deferredLinks,
					bumpedRevisions:   m.bumpedRevisions,
				}); err != nil {
					return err
				}
			}
		}
	}
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		return err
	}
	db.RestrictFoldProject(&projection, projectUID)
	if err := publications.EnsureProjection(ctx, tx, projectID, projection, opts.issueScope); err != nil {
		return err
	}

	runCron := opts.reconcileCron
	if len(opts.issueScope) == 0 {
		runCron = feddb.CronMaterializationNeeded(events, opts.acceptedEventUIDs)
	}
	if runCron {
		validator := opts.validator
		if validator == nil {
			validator = crondb.NewCronReplayValidator(tx, true)
		}
		if err := crondb.MaterializeCronDefinitions(ctx, tx, projectID, binding.HubProjectUID, projection, validator); err != nil {
			return err
		}
	}
	m.existingIssues, err = federatedIssueRowsByUID(ctx, tx, projectID, opts.issueScope...)
	if err != nil {
		return err
	}
	issueIDs, err := s.reconcileFederatedIssues(ctx, tx, m, projection)
	if err != nil {
		return err
	}
	if err := reconcileFederatedStatusIntentTx(ctx, tx, projectID, events, opts.acceptedEventUIDs, projection); err != nil {
		return err
	}
	if err := reconcileFederatedComments(ctx, tx, projectID, issueIDs, projection, true, opts.issueScope...); err != nil {
		return err
	}
	if err := reconcileFederatedLabels(ctx, tx, projectID, issueIDs, projection, m, false, opts.issueScope...); err != nil {
		return err
	}
	hasStale := false
	for issueUID := range m.existingIssues {
		if _, ok := issueIDs[issueUID]; !ok {
			hasStale = true
			break
		}
	}
	if opts.deferLinksTo != nil && len(opts.issueScope) > 0 {
		scope := append([]string(nil), opts.issueScope...)
		scope = append(scope, opts.extraLinkScope...)
		for issueUID := range m.existingIssues {
			if _, ok := issueIDs[issueUID]; !ok {
				scope = append(scope, issueUID)
			}
		}
		for _, decision := range decisions {
			if decision.IssueUID != "" && decisionNeedsMoveApply(projectID, decision) {
				scope = append(scope, decision.IssueUID)
			}
		}
		*opts.deferLinksTo = append(*opts.deferLinksTo, deferredScopedLinkDest{
			projectID: projectID,
			m:         m,
			issueIDs:  issueIDs,
			scope:     scope,
		})
		return nil
	}
	if opts.reconcileLinks || hasStale || len(deferredLinks) > 0 {
		// federationBindingGroupProjectIDs takes FOR UPDATE on the group's
		// binding rows. Its position here — after this project's events are read
		// — is the transaction's lock-acquisition order under concurrent
		// materialization of two projects in one group. Do not hoist it into the
		// struct's construction above.
		m.groupProjectIDs, err = federationBindingGroupProjectIDs(ctx, tx, m.binding)
		if err != nil {
			return err
		}
		if len(opts.issueScope) > 0 {
			extraLinkScope := append([]string(nil), opts.extraLinkScope...)
			for issueUID := range m.existingIssues {
				if _, ok := issueIDs[issueUID]; !ok {
					extraLinkScope = append(extraLinkScope, issueUID)
				}
			}
			for _, decision := range decisions {
				if decision.IssueUID != "" && decisionNeedsMoveApply(projectID, decision) {
					extraLinkScope = append(extraLinkScope, decision.IssueUID)
				}
			}
			var outOfGroupDests []deferredScopedLinkDest
			for _, dl := range deferredLinks {
				if slices.Contains(m.groupProjectIDs, dl.projectID) {
					extraLinkScope = append(extraLinkScope, dl.scope...)
				} else {
					outOfGroupDests = append(outOfGroupDests, dl)
				}
			}
			var plan *feddb.ScopedLinkPlan
			if len(opts.batchEvents) > 0 {
				plan = feddb.BuildScopedLinkPlan(opts.issueScope, extraLinkScope, opts.batchEvents, true)
			} else {
				plan = feddb.BuildScopedLinkPlan(opts.issueScope, extraLinkScope, nil, false)
			}
			for _, uid := range opts.extraParentChildren {
				if uid != "" {
					plan.ParentChildren[uid] = struct{}{}
				}
			}
			if err := reconcileFederatedLinkGroupScopedPlan(ctx, tx, m, issueIDs, plan); err != nil {
				return err
			}
			for _, dl := range outOfGroupDests {
				dl.m.groupProjectIDs, err = federationBindingGroupProjectIDs(ctx, tx, dl.m.binding)
				if err != nil {
					return err
				}
				destPlan := feddb.BuildScopedLinkPlan(dl.scope, nil, nil, false)
				if err := reconcileFederatedLinkGroupScopedPlan(ctx, tx, dl.m, dl.issueIDs, destPlan); err != nil {
					return err
				}
			}
		} else if err := reconcileFederatedLinkGroup(ctx, tx, m, issueIDs); err != nil {
			return err
		}
	}
	for _, dl := range deferredLinks {
		if err := pruneFederatedIssues(ctx, tx, dl.m, dl.issueIDs); err != nil {
			return err
		}
	}
	if err := pruneFederatedIssues(ctx, tx, m, issueIDs); err != nil {
		return err
	}
	if len(opts.issueScope) == 0 {
		if metadata := projection.ProjectMetadata[m.binding.HubProjectUID]; len(metadata) > 0 {
			_, err := tx.ExecContext(ctx, `UPDATE projects SET metadata=$1,revision=revision+1
WHERE id=$2 AND metadata IS DISTINCT FROM $1`, string(metadata), projectID)
			return mapSQLError(err, nil)
		}
	}
	return nil
}

func decisionNeedsMoveApply(projectID int64, d db.FederatedMoveDecision) bool {
	return !d.Joined || !d.Exists || d.SourceID != d.TargetID || d.TargetID != projectID || d.Park || !d.Active
}

func decisionsNeedMoveApply(projectID int64, decisions []db.FederatedMoveDecision, destinations []int64) bool {
	for _, pid := range destinations {
		if pid != projectID {
			return true
		}
	}
	for _, d := range decisions {
		if decisionNeedsMoveApply(projectID, d) {
			return true
		}
	}
	return false
}

func scopedDestinationIssueUIDs(ctx context.Context, tx *sql.Tx, destProjectID int64, decisions []db.FederatedMoveDecision, projection db.FoldProjection) ([]string, error) {
	var destUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, destProjectID).Scan(&destUID); err != nil {
		return nil, mapSQLError(err, nil)
	}
	seen := map[string]struct{}{}
	var out []string
	add := func(uid string) {
		if uid == "" {
			return
		}
		if _, ok := seen[uid]; ok {
			return
		}
		seen[uid] = struct{}{}
		out = append(out, uid)
	}
	for _, d := range decisions {
		if d.TargetID == destProjectID {
			add(d.IssueUID)
		}
	}
	for uid, issue := range projection.Issues {
		if issue.ProjectUID == destUID {
			add(uid)
		}
	}
	return out, nil
}

type federatedIssueRow struct {
	id      int64
	shortID string
	title   string
	body    string
	deleted bool
}

func (s *Store) reconcileFederatedIssues(
	ctx context.Context,
	tx *sql.Tx,
	m *federatedMaterialization,
	projection db.FoldProjection,
) (map[string]int64, error) {
	existing := m.existingIssues
	projectID := m.projectID
	output := map[string]int64{}
	for _, issue := range projection.SortedIssues() {
		issueUID := issue.UID
		row, exists := existing[issueUID]
		shortIDValue, err := resolveFederatedIssueShortID(ctx, tx, projectID, issue, row, exists)
		if err != nil {
			return nil, err
		}
		metadata := jsontext.Value(`{}`)
		if value := projection.IssueMetadata[issueUID]; len(value) > 0 {
			metadata = value
		}
		updatedAt := issue.UpdatedAt
		if updatedAt == "" {
			updatedAt = issue.CreatedAt
		}
		if exists {
			if err := rejectExternalRootContentMutationTx(
				ctx, tx, row.id,
				issue.Title != row.title || issue.Body != row.body || (issue.DeletedAt != nil) != row.deleted,
			); err != nil {
				if errors.Is(err, db.ErrExternalRootContentOwned) {
					return nil, fmt.Errorf("%w: %w", db.ErrFederationIngestValidation, err)
				}
				return nil, err
			}
			res, err := tx.ExecContext(ctx, `UPDATE issues SET short_id=$1,title=$2,body=$3,status=$4,
closed_reason=$5,owner=$6,assignment_expires_on=$7,priority=$8,author=$9,created_at=$10,updated_at=$11,
closed_at=$12,deleted_at=$13,metadata=$14,
revision=revision+1,content_revision=content_revision+CASE
WHEN title IS DISTINCT FROM $2 OR body IS DISTINCT FROM $3 THEN 1 ELSE 0 END
WHERE id=$15 AND ROW(short_id,title,body,status,closed_reason,owner,assignment_expires_on,priority,author,
created_at,updated_at,closed_at,deleted_at,metadata) IS DISTINCT FROM
ROW($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
				shortIDValue, issue.Title, issue.Body, nonEmptyFederationStatus(issue.Status),
				issue.ClosedReason, issue.Owner, issue.AssignmentExpiresOn, issue.Priority, nonEmptyFederationAuthor(issue.Author),
				nonEmptyFederationTime(issue.CreatedAt), nonEmptyFederationTime(updatedAt),
				optionalFederationString(issue.ClosedAt), optionalFederationString(issue.DeletedAt),
				string(metadata), row.id)
			if err != nil {
				return nil, mapSQLError(err, nil)
			}
			if affected, aErr := res.RowsAffected(); aErr == nil && affected > 0 {
				m.markRevisionBumped(row.id)
			}
			output[issueUID] = row.id
			continue
		}
		var issueID int64
		err = tx.QueryRowContext(ctx, `INSERT INTO issues(
uid,project_id,short_id,title,body,status,closed_reason,owner,assignment_expires_on,priority,author,
created_at,updated_at,closed_at,deleted_at,metadata,revision
) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,1) RETURNING id`,
			issue.UID, projectID, shortIDValue, issue.Title, issue.Body,
			nonEmptyFederationStatus(issue.Status), issue.ClosedReason, issue.Owner, issue.AssignmentExpiresOn, issue.Priority,
			nonEmptyFederationAuthor(issue.Author), nonEmptyFederationTime(issue.CreatedAt),
			nonEmptyFederationTime(updatedAt), optionalFederationString(issue.ClosedAt),
			optionalFederationString(issue.DeletedAt), string(metadata)).Scan(&issueID)
		if err != nil {
			return nil, mapSQLError(err, nil)
		}
		if err := feddb.RestoreFederationRecurrence(ctx, tx, projectID, issueID, issue.UID); err != nil {
			return nil, err
		}
		m.markRevisionBumped(issueID)
		output[issueUID] = issueID
	}
	return output, nil
}

func resolveFederatedIssueShortID(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	issue db.FoldIssue,
	existing federatedIssueRow,
	hasExisting bool,
) (string, error) {
	minimum := shortid.MinLength
	if issue.ShortID != "" {
		if !shortid.Valid(issue.ShortID) {
			return "", fmt.Errorf("invalid federated short_id %q", issue.ShortID)
		}
		expected, err := shortid.Derive(issue.UID, len(issue.ShortID))
		if err != nil || expected != issue.ShortID {
			return "", fmt.Errorf("federated short_id %q does not match uid %q", issue.ShortID, issue.UID)
		}
		minimum = len(issue.ShortID)
	}
	if hasExisting && len(existing.shortID) > minimum {
		minimum = len(existing.shortID)
	}
	for length := minimum; length <= shortid.MaxLength; length++ {
		candidate, err := shortid.Derive(issue.UID, length)
		if err != nil {
			return "", err
		}
		var occupied bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(
SELECT 1 FROM issues WHERE project_id=$1 AND short_id=$2 AND uid<>$3
UNION ALL SELECT 1 FROM purge_log WHERE project_id=$1 AND short_id=$2
)`, projectID, candidate, issue.UID).Scan(&occupied)
		if err != nil {
			return "", mapSQLError(err, nil)
		}
		if !occupied {
			historical, err := db.MovedIssueUID(ctx, tx, projectID, candidate, true)
			if err == nil {
				occupied = historical != issue.UID
			} else if !errors.Is(err, db.ErrNotFound) {
				return "", err
			}
		}
		if !occupied {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("short_id auto-extend exhausted for uid %s", issue.UID)
}

func federatedIssueRowsByUID(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	scope ...string,
) (map[string]federatedIssueRow, error) {
	query := `SELECT uid,id,short_id,title,body,deleted_at IS NOT NULL FROM issues WHERE project_id=$1`
	args := []any{projectID}
	if len(scope) > 0 {
		query += ` AND uid = ANY($2::text[])`
		args = append(args, scope)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	output := map[string]federatedIssueRow{}
	for rows.Next() {
		var issueUID string
		var row federatedIssueRow
		if err := rows.Scan(&issueUID, &row.id, &row.shortID, &row.title, &row.body, &row.deleted); err != nil {
			return nil, mapSQLError(err, nil)
		}
		output[issueUID] = row
	}
	return output, mapSQLError(rows.Err(), nil)
}

func reconcileFederatedComments(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	issueIDs map[string]int64,
	projection db.FoldProjection,
	pruneMissing bool,
	scope ...string,
) error {
	existing, err := federatedCommentRowsByUID(ctx, tx, projectID, scope...)
	if err != nil {
		return err
	}
	sorted := projection.SortedComments()
	desired := make(map[string]struct{}, len(sorted))
	for _, comment := range sorted {
		desired[comment.UID] = struct{}{}
	}
	for commentUID, row := range existing {
		if !pruneMissing {
			continue
		}
		if _, ok := desired[commentUID]; ok {
			continue
		}
		owned, err := federatedExternalCommentOwnedTx(ctx, tx, row.id)
		if err != nil {
			return err
		}
		if owned {
			return fmt.Errorf("%w: %w", db.ErrFederationIngestValidation, db.ErrExternalCommentContentOwned)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM comments WHERE id=$1`, row.id); err != nil {
			return mapSQLError(err, nil)
		}
	}
	for _, comment := range sorted {
		commentUID := comment.UID
		issueID, ok := issueIDs[comment.IssueUID]
		if !ok {
			return fmt.Errorf("federated comment %s references unknown issue %s", commentUID, comment.IssueUID)
		}
		if row, ok := existing[commentUID]; ok {
			// A fold visits all existing comments, even when the incoming batch
			// changed none of them. Avoid per-comment queries and writes while
			// the ingest transaction holds the event-ordering fence.
			if row.issueID == issueID && row.author == nonEmptyFederationAuthor(comment.Author) &&
				row.teammate == comment.Teammate && row.body == comment.Body &&
				row.createdAt == nonEmptyFederationTime(comment.CreatedAt) && row.replyTo == comment.ReplyToUID && row.replyKind == comment.ReplyKind && row.editedAt == comment.EditedAt {
				continue
			}
			owned, err := federatedExternalCommentOwnedTx(ctx, tx, row.id)
			if err != nil {
				return err
			}
			if owned {
				if comment.Body != row.body || comment.Teammate != row.teammate {
					return fmt.Errorf("%w: %w", db.ErrFederationIngestValidation, db.ErrExternalCommentContentOwned)
				}
				continue
			}
			_, err = tx.ExecContext(ctx, `UPDATE comments SET issue_id=$1,author=$2,body=$3,created_at=$4,teammate=NULLIF($5, ''),reply_to_uid=NULLIF($7, ''),reply_kind=NULLIF($8, ''),edited_at=NULLIF($9, '')
WHERE id=$6`, issueID, nonEmptyFederationAuthor(comment.Author), comment.Body,
				nonEmptyFederationTime(comment.CreatedAt), comment.Teammate, row.id, comment.ReplyToUID, comment.ReplyKind, comment.EditedAt)
			if err != nil {
				return mapSQLError(err, nil)
			}
			continue
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO comments(uid,issue_id,author,body,created_at,teammate,reply_to_uid,reply_kind,edited_at) VALUES($1,$2,$3,$4,$5,NULLIF($6, ''),NULLIF($7, ''),NULLIF($8, ''),NULLIF($9, ''))`,
			comment.UID, issueID, nonEmptyFederationAuthor(comment.Author), comment.Body,
			nonEmptyFederationTime(comment.CreatedAt), comment.Teammate, comment.ReplyToUID, comment.ReplyKind, comment.EditedAt)
		if err != nil {
			return mapSQLError(err, nil)
		}
	}
	return nil
}

type federatedCommentRow struct {
	replyTo, replyKind, editedAt string
	id                           int64
	issueID                      int64
	author                       string
	teammate                     string
	body                         string
	createdAt                    string
}

func federatedExternalCommentOwnedTx(ctx context.Context, tx *sql.Tx, commentID int64) (bool, error) {
	var owned bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1
		FROM import_mappings m
		JOIN comments c ON c.id = m.comment_id AND c.issue_id = m.issue_id
		JOIN external_root_bindings b
		  ON b.project_id = m.project_id
		 AND b.issue_id = m.issue_id
		 AND m.source = 'connector:' || b.connector_instance || ':binding:' || b.uid
		WHERE m.object_type = 'comment' AND m.comment_id = $1 AND b.active = 1
	)`, commentID).Scan(&owned); err != nil {
		return false, fmt.Errorf("check federated external comment ownership: %w", mapSQLError(err, nil))
	}
	return owned, nil
}

func federatedCommentRowsByUID(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	scope ...string,
) (map[string]federatedCommentRow, error) {
	query := `SELECT c.uid,c.id,c.issue_id,c.author,c.body,c.created_at,c.teammate,c.reply_to_uid,c.reply_kind,c.edited_at FROM comments c
JOIN issues i ON i.id=c.issue_id WHERE i.project_id=$1`
	args := []any{projectID}
	if len(scope) > 0 {
		query += ` AND i.uid = ANY($2::text[])`
		args = append(args, scope)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	output := map[string]federatedCommentRow{}
	for rows.Next() {
		var commentUID string
		var row federatedCommentRow
		var teammate, replyTo, replyKind, editedAt sql.NullString
		if err := rows.Scan(&commentUID, &row.id, &row.issueID, &row.author, &row.body, &row.createdAt, &teammate, &replyTo, &replyKind, &editedAt); err != nil {
			return nil, mapSQLError(err, nil)
		}
		row.teammate = teammate.String
		row.replyTo, row.replyKind, row.editedAt = replyTo.String, replyKind.String, editedAt.String
		output[commentUID] = row
	}
	return output, mapSQLError(rows.Err(), nil)
}

type federatedLabelKey struct {
	issueID int64
	label   string
}

func reconcileFederatedLabels(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	issueIDs map[string]int64,
	projection db.FoldProjection,
	m *federatedMaterialization,
	deleteOnlyMentioned bool,
	scope ...string,
) error {
	existing, err := federatedLabelKeys(ctx, tx, projectID, scope...)
	if err != nil {
		return err
	}
	desired := map[federatedLabelKey]struct{}{}
	for _, key := range projection.PresentLabels() {
		issueID, ok := issueIDs[key.IssueUID]
		if !ok {
			return fmt.Errorf("federated label %s references unknown issue %s", key.Label, key.IssueUID)
		}
		desired[federatedLabelKey{issueID: issueID, label: key.Label}] = struct{}{}
	}
	var uidByIssueID map[int64]string
	if deleteOnlyMentioned {
		uidByIssueID = make(map[int64]string, len(issueIDs))
		for uid, id := range issueIDs {
			uidByIssueID[id] = uid
		}
	}
	var changedIssues []int64
	for key := range existing {
		if deleteOnlyMentioned {
			issueUID := uidByIssueID[key.issueID]
			if _, ok := projection.Labels[db.FoldLabelKey{IssueUID: issueUID, Label: key.label}]; !ok {
				continue
			}
		}
		if _, ok := desired[key]; ok {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM issue_labels WHERE issue_id=$1 AND label=$2`, key.issueID, key.label); err != nil {
			return mapSQLError(err, nil)
		}
		changedIssues = append(changedIssues, key.issueID)
	}
	for key := range desired {
		if _, ok := existing[key]; ok {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO issue_labels(issue_id,label,author) VALUES($1,$2,'federation')`,
			key.issueID, key.label); err != nil {
			return mapSQLError(err, nil)
		}
		changedIssues = append(changedIssues, key.issueID)
	}
	return m.bumpUnbumpedRevisionsTx(ctx, tx, changedIssues)
}

func federatedLabelKeys(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	scope ...string,
) (map[federatedLabelKey]struct{}, error) {
	query := `SELECT il.issue_id,il.label FROM issue_labels il
JOIN issues i ON i.id=il.issue_id WHERE i.project_id=$1`
	args := []any{projectID}
	if len(scope) > 0 {
		query += ` AND i.uid = ANY($2::text[])`
		args = append(args, scope)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	output := map[federatedLabelKey]struct{}{}
	for rows.Next() {
		var key federatedLabelKey
		if err := rows.Scan(&key.issueID, &key.label); err != nil {
			return nil, mapSQLError(err, nil)
		}
		output[key] = struct{}{}
	}
	return output, mapSQLError(rows.Err(), nil)
}

func pruneFederatedIssues(
	ctx context.Context,
	tx *sql.Tx,
	m *federatedMaterialization,
	issueIDs map[string]int64,
) error {
	// Candidates come from the snapshot taken before reconcile inserted
	// anything, so a row this pass just created is structurally unable to be a
	// prune candidate.
	var candidates []int64
	for issueUID, row := range m.existingIssues {
		if _, ok := issueIDs[issueUID]; ok {
			continue
		}
		candidates = append(candidates, row.id)
	}
	if len(candidates) == 0 {
		return nil
	}
	// Keep issues referenced by claims across replay batches.
	// One anti-join instead of one count(*) per candidate.
	rows, err := tx.QueryContext(ctx, `SELECT candidate.id
FROM unnest($1::bigint[]) AS candidate(id)
WHERE NOT EXISTS (
  SELECT 1 FROM events e WHERE e.issue_id=candidate.id OR e.related_issue_id=candidate.id
)
AND NOT EXISTS (
  SELECT 1 FROM pending_claim_requests r WHERE r.issue_id=candidate.id AND r.rejected_at IS NULL AND r.resolved_at IS NULL
)
AND NOT EXISTS (
  SELECT 1 FROM issue_claims c WHERE c.issue_id=candidate.id
)`, candidates)
	if err != nil {
		return mapSQLError(err, nil)
	}
	var unreferenced []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return mapSQLError(err, nil)
		}
		unreferenced = append(unreferenced, id)
	}
	if err := rows.Close(); err != nil {
		return mapSQLError(err, nil)
	}
	if err := rows.Err(); err != nil {
		return mapSQLError(err, nil)
	}
	if len(unreferenced) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM pending_claim_requests WHERE issue_id = ANY($1::bigint[])`, unreferenced); err != nil {
		return mapSQLError(err, nil)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM issues WHERE id = ANY($1::bigint[])`, unreferenced); err != nil {
		return mapSQLError(err, nil)
	}
	var project db.Project
	if err := tx.QueryRowContext(ctx, `SELECT id,uid,name FROM projects WHERE id=$1`, m.projectID).Scan(&project.ID, &project.UID, &project.Name); err != nil {
		return mapSQLError(err, nil)
	}
	if err := lockEventSequenceTx(ctx, tx); err != nil {
		return err
	}
	var cursor int64
	if err := tx.QueryRowContext(ctx, `SELECT nextval(pg_get_serial_sequence('events','id')::regclass)`).Scan(&cursor); err != nil {
		return err
	}
	return feddb.RecordFederationProjectUIReset(ctx, tx, project, cursor)
}

func nonEmptyFederationTime(value string) string {
	if value != "" {
		return value
	}
	return "1970-01-01T00:00:00.000Z"
}

func nonEmptyFederationStatus(value string) string {
	if value != "" {
		return value
	}
	return "open"
}

func optionalFederationString(value *string) any {
	if value == nil || strings.TrimSpace(*value) == "" {
		return nil
	}
	return *value
}
