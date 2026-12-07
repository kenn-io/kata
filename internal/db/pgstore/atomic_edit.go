package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/db"
)

// EditIssueAtomic applies scalar, priority, and relationship changes in one
// serializable transaction. A failure in any later relationship operation
// rolls back all earlier changes and events.
func (s *Store) EditIssueAtomic(ctx context.Context, params db.EditIssueAtomicParams) (db.EditIssueAtomicResult, error) {
	var result db.EditIssueAtomicResult
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		result = db.EditIssueAtomicResult{}
		// Lock the edited issue and every link target FOR UPDATE in ascending
		// ID order before taking shared locks or the global event-ordering
		// lock so concurrent edits sharing a target cannot deadlock on a
		// shared-to-exclusive lock upgrade.
		if err := lockAtomicEditIssuesTx(ctx, tx, params); err != nil {
			return err
		}
		projectUID, err := issueProjectUIDTx(ctx, tx, params.IssueID)
		if err != nil {
			return err
		}
		if err := db.CheckProjectAccessTransaction(ctx, tx, projectUID); err != nil {
			return err
		}
		current, project, err := lockedIssueTx(ctx, tx, params.IssueID, false)
		if err != nil {
			return err
		}
		if err := ensureProjectWritableTx(ctx, tx, project.ID); err != nil {
			return err
		}
		if params.IfMatchRev != nil && *params.IfMatchRev != current.Revision {
			return &db.RevisionConflictError{CurrentRevision: current.Revision}
		}
		if params.ExpectedContentRevision != nil && *params.ExpectedContentRevision != current.ContentRevision {
			return &db.ContentRevisionConflictError{CurrentContentRevision: current.ContentRevision}
		}
		if err := validateExpectedLinkProjectUIDsTx(ctx, tx, params.ExpectedLinkProjectUIDs); err != nil {
			return err
		}
		params.Actor, err = effectiveLocalMutationActorTx(ctx, tx, project.ID, params.Actor)
		if err != nil {
			return err
		}
		updatedAt := mutationTimestamp()
		revChanged := false

		fieldPlan, err := db.PlanIssueFieldEdit(current, params.Title, params.Body, params.Owner, updatedAt)
		if err != nil {
			return err
		}
		if err := rejectExternalRootContentMutationTx(ctx, tx, current.ID, fieldPlan.ContentChanged()); err != nil {
			return err
		}
		if fieldPlan.Changed() {
			sets := make([]string, 0, 5)
			args := make([]any, 0, 6)
			if fieldPlan.TitleChanged {
				args = append(args, *params.Title)
				sets = append(sets, fmt.Sprintf("title = $%d", len(args)))
			}
			if fieldPlan.BodyChanged {
				args = append(args, *params.Body)
				sets = append(sets, fmt.Sprintf("body = $%d", len(args)))
			}
			if fieldPlan.OwnerChanged {
				args = append(args, fieldPlan.Owner)
				sets = append(sets, fmt.Sprintf("owner = $%d", len(args)))
				sets = append(sets, "assignment_expires_on = NULL")
				revChanged = true
			}
			args = append(args, updatedAt)
			sets = append(sets, fmt.Sprintf("updated_at = $%d", len(args)))
			if fieldPlan.ContentChanged() {
				sets = append(sets, "content_revision = content_revision + 1")
			}
			args = append(args, current.ID)
			query := `UPDATE issues SET ` + strings.Join(sets, ", ") + fmt.Sprintf(` WHERE id = $%d`, len(args)) // #nosec G202 -- fragments are fixed literals
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				return mapSQLError(err, nil)
			}
			event, err := s.insertEventTx(ctx, tx,
				issueEventInput(current, project, "issue.updated", params.Actor, fieldPlan.Payload))
			if err != nil {
				return err
			}
			result.Events = append(result.Events, event)
			result.AnyChange = true
		}

		if params.SetPriority != nil || params.ClearPriority {
			var next *int64
			if !params.ClearPriority {
				next = params.SetPriority
			}
			if !equalIntPointers(current.Priority, next) {
				if _, err := tx.ExecContext(ctx,
					`UPDATE issues SET priority = $1, updated_at = $2 WHERE id = $3`,
					next, updatedAt, current.ID); err != nil {
					return mapSQLError(err, nil)
				}
				eventType, payload, err := db.PriorityEventPayload(current.Priority, next, updatedAt)
				if err != nil {
					return err
				}
				event, err := s.insertEventTx(ctx, tx,
					issueEventInput(current, project, eventType, params.Actor, payload))
				if err != nil {
					return err
				}
				result.Events = append(result.Events, event)
				result.AnyChange = true
				revChanged = true
			}
		}

		linksChanged, peerIDs, err := s.applyAtomicLinkDeltaTx(ctx, tx, current, params, &result.Changes, updatedAt)
		if err != nil {
			return err
		}
		if linksChanged {
			payload, err := db.LinksChangedPayload(result.Changes, updatedAt)
			if err != nil {
				return fmt.Errorf("marshal links_changed payload: %w", err)
			}
			peerID, peerUID, err := atomicSinglePeerTx(ctx, tx, result.Changes)
			if err != nil {
				return err
			}
			event, err := s.insertEventTx(ctx, tx, eventInsert{
				ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
				IssueID: &current.ID, IssueUID: &current.UID,
				RelatedIssueID: peerID, RelatedIssueUID: peerUID,
				Type: "issue.links_changed", Actor: params.Actor, Payload: string(payload),
			})
			if err != nil {
				return err
			}
			result.Events = append(result.Events, event)
			result.AnyChange = true
			revChanged = true
		}

		if revChanged {
			peerIDs = append(peerIDs, current.ID)
		}
		if err := bumpIssueRevisionsTx(ctx, tx, peerIDs); err != nil {
			return err
		}

		result.Issue, err = scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id = $1`, current.ID))
		return err
	})
	return result, err
}

func issueProjectUIDTx(ctx context.Context, tx *sql.Tx, issueID int64) (string, error) {
	var projectUID string
	err := tx.QueryRowContext(ctx, `
		SELECT p.uid
		  FROM issues i JOIN projects p ON p.id = i.project_id
		 WHERE i.id = $1 AND i.deleted_at IS NULL AND p.deleted_at IS NULL
		 FOR UPDATE OF i`,
		issueID,
	).Scan(&projectUID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", db.ErrNotFound
	}
	if err != nil {
		return "", mapSQLError(err, nil)
	}
	return projectUID, nil
}

func linkedParentProjectUIDTx(ctx context.Context, tx *sql.Tx, issueID int64) (string, error) {
	var projectUID string
	err := tx.QueryRowContext(ctx, `
		SELECT p.uid
		  FROM issues i JOIN projects p ON p.id = i.project_id
		 WHERE i.id = $1
		 FOR UPDATE OF i`,
		issueID,
	).Scan(&projectUID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", db.ErrNotFound
	}
	if err != nil {
		return "", mapSQLError(err, nil)
	}
	return projectUID, nil
}

func validateExpectedLinkProjectUIDsTx(ctx context.Context, tx *sql.Tx, expected map[int64]string) error {
	ids := make([]int64, 0, len(expected))
	for issueID := range expected {
		ids = append(ids, issueID)
	}
	slices.Sort(ids)
	for _, issueID := range ids {
		var projectUID string
		// Every issue in expected is already locked FOR UPDATE by lockAtomicEditIssuesTx.
		err := tx.QueryRowContext(ctx, `
			SELECT p.uid
			  FROM issues i
			  JOIN projects p ON p.id = i.project_id
			 WHERE i.id = $1`, issueID).Scan(&projectUID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && projectUID != expected[issueID] {
			return &db.LinkTargetNotFoundError{Number: issueID}
		}
		if err != nil {
			return mapSQLError(err, nil)
		}
	}
	return nil
}

// requireAddableLinkTargetTx share-locks an add-side link target's project row
// and rejects the add when that project is archived. Callers already lock the
// target issue FOR UPDATE in ascending ID order before invoking this helper;
// the shared project lock serializes against RemoveProject's FOR UPDATE so an
// archival cannot commit between this check and the link insert.
func requireAddableLinkTargetTx(ctx context.Context, tx *sql.Tx, targetID int64) error {
	var shortID, projectName string
	var archived bool
	err := tx.QueryRowContext(ctx, `
		SELECT i.short_id, p.name, p.deleted_at IS NOT NULL
		  FROM issues i
		  JOIN projects p ON p.id = i.project_id
		 WHERE i.id = $1
		 FOR SHARE OF p`, targetID).Scan(&shortID, &projectName, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return &db.LinkTargetNotFoundError{Number: targetID}
	}
	if err != nil {
		return mapSQLError(err, nil)
	}
	if archived {
		return &db.LinkTargetArchivedError{Number: targetID, ShortID: shortID, Project: projectName}
	}
	return nil
}

func lockAtomicEditIssuesTx(ctx context.Context, tx *sql.Tx, params db.EditIssueAtomicParams) error {
	ids := slices.Concat(
		[]int64{params.IssueID},
		params.AddBlocks, params.RemoveBlocks,
		params.AddBlockedBy, params.RemoveBlockedBy,
		params.AddRelated, params.RemoveRelated,
	)
	for issueID := range params.ExpectedLinkProjectUIDs {
		ids = append(ids, issueID)
	}
	if params.SetParent != nil {
		ids = append(ids, *params.SetParent)
		var existingParentID int64
		err := tx.QueryRowContext(ctx,
			`SELECT to_issue_id FROM links WHERE from_issue_id = $1 AND type = 'parent'`,
			params.IssueID).Scan(&existingParentID)
		if err == nil {
			ids = append(ids, existingParentID)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return mapSQLError(err, nil)
		}
	}
	if params.RemoveParent != nil {
		ids = append(ids, *params.RemoveParent)
	}
	return lockIssuesByIDOrderTx(ctx, tx, ids...)
}

func (s *Store) applyAtomicLinkDeltaTx(
	ctx context.Context,
	tx *sql.Tx,
	issue db.Issue,
	params db.EditIssueAtomicParams,
	changes *db.AtomicEditChanges,
	updatedAt string,
) (bool, []int64, error) {
	peers := []int64{issue.ID}
	peers = append(peers, params.AddBlocks...)
	peers = append(peers, params.AddBlockedBy...)
	peers = append(peers, params.AddRelated...)
	peers = append(peers, params.RemoveBlocks...)
	peers = append(peers, params.RemoveBlockedBy...)
	peers = append(peers, params.RemoveRelated...)
	if params.SetParent != nil {
		peers = append(peers, *params.SetParent)
	}
	if params.RemoveParent != nil {
		peers = append(peers, *params.RemoveParent)
	}
	var parent int64
	if err := tx.QueryRowContext(ctx, `SELECT to_issue_id FROM links WHERE from_issue_id=$1 AND type='parent'`, issue.ID).Scan(&parent); err == nil {
		peers = append(peers, parent)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, nil, err
	}
	if err := ensureAdoptionIssuesTx(ctx, tx, peers...); err != nil {
		return false, nil, err
	}

	changed := false
	var changedPeers []int64
	if params.SetParent != nil || params.RemoveParent != nil {
		if _, err := tx.ExecContext(ctx,
			`SELECT pg_advisory_xact_lock(hashtext(current_schema()), hashint8($1))`, issue.ID); err != nil {
			return changed, changedPeers, mapSQLError(err, nil)
		}
	}
	if params.SetParent != nil {
		target, err := atomicIssueByIDTx(ctx, tx, *params.SetParent, false)
		if errors.Is(err, db.ErrNotFound) {
			return changed, changedPeers, &db.LinkTargetNotFoundError{Number: *params.SetParent}
		}
		if err != nil {
			return changed, changedPeers, err
		}
		if target.ID == issue.ID {
			return changed, changedPeers, db.ErrSelfLink
		}
		if err := checkLinkEndpointsProjectAccessTx(ctx, tx, issue.ID, target.ID); err != nil {
			return changed, changedPeers, err
		}
		if err := requireAddableLinkTargetTx(ctx, tx, target.ID); err != nil {
			return changed, changedPeers, err
		}
		if err := assertNoParentCycleTx(ctx, tx, issue.ID, target.ID); err != nil {
			return changed, changedPeers, err
		}
		existing, err := atomicLinkByEndpointsTx(ctx, tx, issue.ID, 0, "parent", true)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return changed, changedPeers, err
		}
		if errors.Is(err, db.ErrNotFound) || existing.ToIssueID != target.ID {
			if err == nil {
				parentProjectUID, uidErr := linkedParentProjectUIDTx(ctx, tx, existing.ToIssueID)
				if uidErr != nil {
					return changed, changedPeers, uidErr
				}
				if err := db.CheckProjectAccessTransaction(ctx, tx, parentProjectUID); err != nil {
					return changed, changedPeers, err
				}
				identity, identityErr := atomicPeerIdentityTx(ctx, tx, existing.ToIssueID)
				if identityErr != nil {
					return changed, changedPeers, identityErr
				}
				deleted, deleteErr := deleteAtomicLinkTx(ctx, tx, existing.ID)
				if deleteErr != nil {
					return changed, changedPeers, deleteErr
				}
				if deleted {
					changes.ParentRemoved = &identity
					changedPeers = append(changedPeers, existing.ToIssueID)
					changed = true
				}
			}
			_, insertErr := insertLinkTx(ctx, tx, db.CreateLinkParams{
				FromIssueID: issue.ID, ToIssueID: target.ID, Type: "parent", Author: params.Actor,
			})
			if insertErr != nil && !errors.Is(insertErr, db.ErrLinkExists) {
				return changed, changedPeers, insertErr
			}
			if insertErr == nil {
				identity, identityErr := atomicPeerIdentityTx(ctx, tx, target.ID)
				if identityErr != nil {
					return changed, changedPeers, identityErr
				}
				changes.ParentSet = &identity
				changedPeers = append(changedPeers, target.ID)
				changed = true
			}
		}
	}

	if params.RemoveParent != nil {
		existing, err := atomicLinkByEndpointsTx(ctx, tx, issue.ID, 0, "parent", true)
		if errors.Is(err, db.ErrNotFound) {
			return changed, changedPeers, db.ErrParentMismatch
		}
		if err != nil {
			return changed, changedPeers, err
		}
		if existing.ToIssueID != *params.RemoveParent {
			return changed, changedPeers, db.ErrParentMismatch
		}
		if err := checkLinkEndpointsProjectAccessTx(ctx, tx, issue.ID, existing.ToIssueID); err != nil {
			return changed, changedPeers, err
		}
		identity, err := atomicPeerIdentityTx(ctx, tx, existing.ToIssueID)
		if err != nil {
			return changed, changedPeers, err
		}
		deleted, err := deleteAtomicLinkTx(ctx, tx, existing.ID)
		if err != nil {
			return changed, changedPeers, err
		}
		if !deleted {
			return changed, changedPeers, db.ErrParentMismatch
		}
		changes.ParentRemoved = &identity
		changedPeers = append(changedPeers, existing.ToIssueID)
		changed = true
	}

	for _, targetID := range params.AddBlocks {
		added, peer, err := atomicAddEdgeTx(ctx, tx, issue, targetID, "blocks", params.Actor, false)
		if err != nil {
			return changed, changedPeers, err
		}
		if added {
			changes.BlocksAdded = append(changes.BlocksAdded, peer)
			changedPeers = append(changedPeers, targetID)
			changed = true
		}
	}
	for _, targetID := range params.AddBlockedBy {
		added, peer, err := atomicAddEdgeTx(ctx, tx, issue, targetID, "blocks", params.Actor, true)
		if err != nil {
			return changed, changedPeers, err
		}
		if added {
			changes.BlockedByAdded = append(changes.BlockedByAdded, peer)
			changedPeers = append(changedPeers, targetID)
			changed = true
		}
	}
	for _, targetID := range params.AddRelated {
		added, peer, err := atomicAddEdgeTx(ctx, tx, issue, targetID, "related", params.Actor, false)
		if err != nil {
			return changed, changedPeers, err
		}
		if added {
			changes.RelatedAdded = append(changes.RelatedAdded, peer)
			changedPeers = append(changedPeers, targetID)
			changed = true
		}
	}
	for _, targetID := range params.RemoveBlocks {
		removed, peer, err := atomicRemoveEdgeTx(ctx, tx, issue, targetID, "blocks", false)
		if err != nil {
			return changed, changedPeers, err
		}
		if removed {
			changes.BlocksRemoved = append(changes.BlocksRemoved, peer)
			changedPeers = append(changedPeers, targetID)
			changed = true
		}
	}
	for _, targetID := range params.RemoveBlockedBy {
		removed, peer, err := atomicRemoveEdgeTx(ctx, tx, issue, targetID, "blocks", true)
		if err != nil {
			return changed, changedPeers, err
		}
		if removed {
			changes.BlockedByRemoved = append(changes.BlockedByRemoved, peer)
			changedPeers = append(changedPeers, targetID)
			changed = true
		}
	}
	for _, targetID := range params.RemoveRelated {
		removed, peer, err := atomicRemoveEdgeTx(ctx, tx, issue, targetID, "related", false)
		if err != nil {
			return changed, changedPeers, err
		}
		if removed {
			changes.RelatedRemoved = append(changes.RelatedRemoved, peer)
			changedPeers = append(changedPeers, targetID)
			changed = true
		}
	}
	if changed {
		_, err := tx.ExecContext(ctx, `UPDATE issues SET updated_at = $1 WHERE id = $2`, updatedAt, issue.ID)
		return true, changedPeers, mapSQLError(err, nil)
	}
	return false, nil, nil
}

func lockIssuesByIDOrderTx(ctx context.Context, tx *sql.Tx, ids ...int64) error {
	if len(ids) == 0 {
		return nil
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	// Share-lock involved projects in ascending ID order before taking
	// exclusive issue locks so link and atomic-edit transactions match
	// ImportBatch and RemoveProject's project-before-issue lock order.
	projectRows, err := tx.QueryContext(ctx, `
		SELECT id
		  FROM projects
		 WHERE id IN (SELECT DISTINCT project_id FROM issues WHERE id = ANY($1::bigint[]))
		 ORDER BY id
		 FOR SHARE`, sorted)
	if err != nil {
		return mapSQLError(err, nil)
	}
	for projectRows.Next() {
		var ignored int64
		if err := projectRows.Scan(&ignored); err != nil {
			_ = projectRows.Close()
			return mapSQLError(err, nil)
		}
	}
	if err := projectRows.Close(); err != nil {
		return mapSQLError(err, nil)
	}
	if err := projectRows.Err(); err != nil {
		return mapSQLError(err, nil)
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM issues WHERE id = ANY($1::bigint[]) ORDER BY id FOR UPDATE`, sorted)
	if err != nil {
		return mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var ignored int64
		if err := rows.Scan(&ignored); err != nil {
			return mapSQLError(err, nil)
		}
	}
	return mapSQLError(rows.Err(), nil)
}

func bumpIssueRevisionsTx(ctx context.Context, tx *sql.Tx, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	_, err := tx.ExecContext(ctx, `
		UPDATE issues i
		   SET revision = i.revision + 1
		  FROM (SELECT id FROM issues WHERE id = ANY($1::bigint[]) ORDER BY id FOR UPDATE) locked
		 WHERE i.id = locked.id`, sorted)
	return mapSQLError(err, nil)
}

func atomicAddEdgeTx(
	ctx context.Context,
	tx *sql.Tx,
	issue db.Issue,
	targetID int64,
	linkType string,
	actor string,
	reverse bool,
) (bool, db.PeerIdentity, error) {
	target, err := atomicIssueByIDTx(ctx, tx, targetID, false)
	if errors.Is(err, db.ErrNotFound) {
		return false, db.PeerIdentity{}, &db.LinkTargetNotFoundError{Number: targetID}
	}
	if err != nil {
		return false, db.PeerIdentity{}, err
	}
	if err := checkLinkEndpointsProjectAccessTx(ctx, tx, issue.ID, target.ID); err != nil {
		return false, db.PeerIdentity{}, err
	}
	if target.ID == issue.ID {
		return false, db.PeerIdentity{}, db.ErrSelfLink
	}
	if err := requireAddableLinkTargetTx(ctx, tx, target.ID); err != nil {
		return false, db.PeerIdentity{}, err
	}
	fromID, toID := issue.ID, target.ID
	if reverse {
		fromID, toID = toID, fromID
	}
	if linkType == "related" && fromID > toID {
		fromID, toID = toID, fromID
	}
	_, err = atomicLinkByEndpointsTx(ctx, tx, fromID, toID, linkType, false)
	if err == nil {
		return false, db.PeerIdentity{}, nil
	}
	if !errors.Is(err, db.ErrNotFound) {
		return false, db.PeerIdentity{}, err
	}
	inserted, err := insertAtomicEdgeTx(ctx, tx, db.CreateLinkParams{
		FromIssueID: fromID, ToIssueID: toID, Type: linkType, Author: actor,
	})
	if err != nil {
		return false, db.PeerIdentity{}, err
	}
	if !inserted {
		return false, db.PeerIdentity{}, nil
	}
	peer, err := atomicPeerIdentityTx(ctx, tx, target.ID)
	return true, peer, err
}

func insertAtomicEdgeTx(ctx context.Context, tx *sql.Tx, params db.CreateLinkParams) (bool, error) {
	if err := checkLinkEndpointsProjectAccessTx(ctx, tx, params.FromIssueID, params.ToIssueID); err != nil {
		return false, err
	}
	if err := ensureRelayLinkBoundaryTx(ctx, tx, params.FromIssueID, params.ToIssueID); err != nil {
		return false, err
	}
	var id int64
	err := tx.QueryRowContext(ctx, `INSERT INTO links(
  from_issue_id, to_issue_id, from_issue_uid, to_issue_uid, type, author
)
SELECT $1, $2, source.uid, target.uid, $3, $4
  FROM issues source, issues target
 WHERE source.id = $1 AND target.id = $2
ON CONFLICT DO NOTHING
RETURNING id`, params.FromIssueID, params.ToIssueID, params.Type, params.Author).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, mapSQLError(err, linkConstraintErrors)
}

func atomicRemoveEdgeTx(
	ctx context.Context,
	tx *sql.Tx,
	issue db.Issue,
	targetID int64,
	linkType string,
	reverse bool,
) (bool, db.PeerIdentity, error) {
	target, err := atomicIssueByIDTx(ctx, tx, targetID, true)
	if errors.Is(err, db.ErrNotFound) {
		return false, db.PeerIdentity{}, nil
	}
	if err != nil {
		return false, db.PeerIdentity{}, err
	}
	if err := checkLinkEndpointsProjectAccessTx(ctx, tx, issue.ID, target.ID); err != nil {
		return false, db.PeerIdentity{}, err
	}
	fromID, toID := issue.ID, target.ID
	if reverse {
		fromID, toID = toID, fromID
	}
	if linkType == "related" && fromID > toID {
		fromID, toID = toID, fromID
	}
	link, err := atomicLinkByEndpointsTx(ctx, tx, fromID, toID, linkType, false)
	if errors.Is(err, db.ErrNotFound) {
		return false, db.PeerIdentity{}, nil
	}
	if err != nil {
		return false, db.PeerIdentity{}, err
	}
	deleted, err := deleteAtomicLinkTx(ctx, tx, link.ID)
	if err != nil || !deleted {
		return false, db.PeerIdentity{}, err
	}
	peer, err := atomicPeerIdentityTx(ctx, tx, target.ID)
	return true, peer, err
}

func atomicIssueByIDTx(ctx context.Context, tx *sql.Tx, issueID int64, includeDeleted bool) (db.Issue, error) {
	query := issueSelect + ` WHERE i.id = $1`
	if !includeDeleted {
		query += ` AND i.deleted_at IS NULL`
	}
	return scanIssue(ctx, tx.QueryRowContext(ctx, query, issueID))
}

func atomicLinkByEndpointsTx(
	ctx context.Context,
	tx *sql.Tx,
	fromID int64,
	toID int64,
	linkType string,
	anyTarget bool,
) (db.Link, error) {
	if anyTarget {
		return scanLink(tx.QueryRowContext(ctx,
			linkSelect+` WHERE from_issue_id = $1 AND type = $2`, fromID, linkType))
	}
	return scanLink(tx.QueryRowContext(ctx,
		linkSelect+` WHERE from_issue_id = $1 AND to_issue_id = $2 AND type = $3`,
		fromID, toID, linkType))
}

func deleteAtomicLinkTx(ctx context.Context, tx *sql.Tx, linkID int64) (bool, error) {
	result, err := tx.ExecContext(ctx, `DELETE FROM links WHERE id = $1`, linkID)
	if err != nil {
		return false, mapSQLError(err, nil)
	}
	count, err := result.RowsAffected()
	return count > 0, err
}

func atomicPeerIdentityTx(ctx context.Context, tx *sql.Tx, issueID int64) (db.PeerIdentity, error) {
	var peer db.PeerIdentity
	err := tx.QueryRowContext(ctx, `SELECT i.short_id, i.uid, p.name, i.status
FROM issues i JOIN projects p ON p.id = i.project_id WHERE i.id = $1`, issueID).
		Scan(&peer.ShortID, &peer.UID, &peer.Project, &peer.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return db.PeerIdentity{}, db.ErrNotFound
	}
	return peer, mapSQLError(err, nil)
}

func atomicSinglePeerTx(
	ctx context.Context,
	tx *sql.Tx,
	changes db.AtomicEditChanges,
) (*int64, *string, error) {
	seen := make(map[string]struct{})
	add := func(peer *db.PeerIdentity) {
		if peer != nil && peer.UID != "" {
			seen[peer.UID] = struct{}{}
		}
	}
	add(changes.ParentSet)
	add(changes.ParentRemoved)
	for _, peers := range [][]db.PeerIdentity{
		changes.BlocksAdded, changes.BlocksRemoved,
		changes.BlockedByAdded, changes.BlockedByRemoved,
		changes.RelatedAdded, changes.RelatedRemoved,
	} {
		for index := range peers {
			add(&peers[index])
		}
	}
	if len(seen) != 1 {
		return nil, nil, nil
	}
	var peerUID string
	for value := range seen {
		peerUID = value
	}
	var peerID int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM issues WHERE uid = $1`, peerUID).Scan(&peerID); err != nil {
		return nil, nil, mapSQLError(err, nil)
	}
	return &peerID, &peerUID, nil
}
