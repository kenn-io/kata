package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
	"go.kenn.io/kata/internal/db/feddb"
)

// errMovePreview rolls back provisional validation updates on a successful preview.
var errMovePreview = errors.New("move preview complete")

// MoveIssueProject rehomes an active issue subtree while preserving
// stable UID relationships and allocating fresh target-local short IDs.
func (s *Store) MoveIssueProject(ctx context.Context, input db.MoveIssueProjectIn) (db.MoveIssueProjectOut, error) {
	var output db.MoveIssueProjectOut
	if input.FromProjectID == input.ToProjectID {
		return output, fmt.Errorf("source and target projects are the same")
	}
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		if err := lockProjectAccessExclusive(ctx, tx); err != nil {
			return err
		}
		output = db.MoveIssueProjectOut{}
		if err := ensureFederatedMoveAllowedTx(ctx, tx, input.FromProjectID, input.ToProjectID); err != nil {
			return err
		}
		inputs, err := db.IssueMoveTreeInputs(ctx, tx, input, true)
		if err != nil {
			return err
		}
		for _, item := range inputs {
			result, err := s.moveIssueProjectTx(ctx, tx, item.In)
			if err != nil {
				return item.Refusal(err)
			}
			if item.Descendant == nil {
				output = result
				output.Events = nil
			}
			output.Issues = append(output.Issues, result.Issue)
			output.Events = append(output.Events, result.Events...)
		}
		writer := s.privateIssueWriter(ctx, tx)
		if input.DryRun {
			if err := db.CheckPrivateIssueReturns(ctx, tx, writer, input.ToProjectID, output.Issues); err != nil {
				return mapSQLError(err, nil)
			}
			return errMovePreview
		}
		writer.Record = func(event db.Event) error {
			_, err := s.insertEventTx(ctx, tx, eventInsert{
				ProjectID: input.ToProjectID, ProjectUID: output.Event.ProjectUID, ProjectName: output.Event.ProjectName,
				IssueID: event.IssueID, IssueUID: event.IssueUID,
				RelatedIssueID: event.RelatedIssueID, RelatedIssueUID: event.RelatedIssueUID,
				Type: event.Type, Actor: event.Actor, Payload: event.Payload, UID: event.UID,
				CreatedAt: event.CreatedAt.UTC().Format(db.EventTimestampFormat),
			})
			return err
		}
		return mapSQLError(db.ApplyPrivateIssueMoves(ctx, tx, writer, input.ToProjectID, output.Events), nil)
	})
	if errors.Is(err, errMovePreview) {
		return output, nil
	}
	return output, err
}

func (s *Store) privateIssueWriter(ctx context.Context, tx *sql.Tx) db.PrivateIssueWriter {
	return db.PrivateIssueWriter{Postgres: true, Origin: s.InstanceUID(), Rehash: func(ids []int64) error {
		return recomputeEventContentHashesTx(ctx, tx, ids)
	}}
}

func (s *Store) moveIssueProjectTx(ctx context.Context, tx *sql.Tx, input db.MoveIssueProjectIn) (db.MoveIssueProjectOut, error) {
	var output db.MoveIssueProjectOut
	err := func() error {
		if err := ensureFederatedMoveAllowedTx(ctx, tx, input.FromProjectID, input.ToProjectID); err != nil {
			return err
		}
		current, source, err := lockedIssueTx(ctx, tx, input.IssueID, false)
		if err != nil {
			return err
		}
		if err := publications.EnsureNoPending(ctx, tx, current.ProjectID, current.ID); err != nil {
			return err
		}
		if current.ProjectID != input.FromProjectID {
			return db.ErrNotFound
		}
		if err := ensureProjectWritableTx(ctx, tx, input.FromProjectID); err != nil {
			return err
		}
		if input.IfMatchRev != current.Revision {
			return &db.RevisionConflictError{CurrentRevision: current.Revision}
		}
		if err := db.CheckFederationKeptIssueMove(ctx, tx, input.FromProjectID, input.ToProjectID); err != nil {
			return err
		}
		if err := feddb.RequireNoPendingFederationImportMappingsForMove(ctx, tx, input.FromProjectID); err != nil {
			return mapSQLError(err, nil)
		}
		if current.RecurrenceID != nil {
			return &db.RecurrencePinnedError{}
		}
		if err := crondb.CheckNativeRecurringParentMove(ctx, tx, true, input.FromProjectID, current.UID); err != nil {
			return err
		}
		if err := lockAndRejectFreshExternalRootClaimsForIssueTx(
			ctx, tx, current.ID, time.Now().UTC().Add(-db.ExternalRootClaimStaleAfter),
		); err != nil {
			return err
		}
		target, err := scanProject(tx.QueryRowContext(ctx,
			projectSelect+` WHERE id = $1 AND deleted_at IS NULL FOR SHARE`, input.ToProjectID))
		if err != nil {
			return err
		}
		if err := ensureProjectWritableTx(ctx, tx, target.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, target.ID); err != nil {
			return mapSQLError(err, nil)
		}
		if err := rejectIssueMoveExternalRootIssueSyncTx(
			ctx, tx, current.ID, source.ID, target.ID,
		); err != nil {
			return err
		}
		if err := publications.EnsureMoveAllowed(ctx, tx, current.ID, source.ID, target.ID); err != nil {
			return err
		}
		mappingCollisions, err := issueMoveImportMappingCollisionsTx(
			ctx, tx, current.ID, source.ID, target.ID,
		)
		if err != nil {
			return err
		}
		if len(mappingCollisions) > 0 {
			return &db.ProjectMergeImportMappingCollisionError{Mappings: mappingCollisions}
		}
		if input.DryRun {
			output.Issue = current
			output.NewRevision = current.Revision
			return nil
		}
		newShortID, err := s.resolveShortIDTx(ctx, tx, target.ID, current.UID, "")
		if err != nil {
			return fmt.Errorf("allocate short_id in target: %w", err)
		}
		newRevision := current.Revision + 1
		updatedAt := mutationTimestamp()
		if _, err := tx.ExecContext(ctx, `UPDATE issues
SET project_id = $1, short_id = $2, revision = $3, updated_at = $4
WHERE id = $5`, target.ID, newShortID, newRevision, updatedAt, current.ID); err != nil {
			return mapSQLError(err, nil)
		}
		// A moved issue changes who can see it, so in-flight requests recheck
		// what they exposed exactly as they do after a policy change.
		if err := bumpProjectAccess(ctx, tx); err != nil {
			return fmt.Errorf("advance project access revision: %w", err)
		}
		if err := rebindIssueEmbeddingArtifactsTx(ctx, tx, current.UID, target.UID); err != nil {
			return fmt.Errorf("rehome embedding artifacts: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE issue_claims SET project_id = $1 WHERE issue_id = $2`, target.ID, current.ID); err != nil {
			return fmt.Errorf("rehome issue claims: %w", mapSQLError(err, nil))
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE pending_claim_requests SET project_id = $1 WHERE issue_id = $2`, target.ID, current.ID); err != nil {
			return fmt.Errorf("rehome pending claim requests: %w", mapSQLError(err, nil))
		}

		// Status state belongs to the source binding; its pending event stays behind.
		if _, err := tx.ExecContext(ctx, `UPDATE import_mappings
SET project_id = $1, observed_status = NULL, observed_status_at = NULL,
    pending_event_uid = NULL, remote_locator = NULL
WHERE issue_id = $2 AND project_id = $3`,
			target.ID, current.ID, source.ID); err != nil {
			return fmt.Errorf("rehome import mappings: %w", mapSQLError(err, nil))
		}
		if _, err := tx.ExecContext(ctx, `UPDATE external_root_bindings
SET project_id = $1 WHERE issue_id = $2`,
			target.ID, current.ID); err != nil {
			return fmt.Errorf("rehome external root bindings: %w", mapSQLError(err, nil))
		}

		commentDisplay, err := db.CommentDisplayContributionsForMove(ctx, tx, current.ID, dollarPlaceholder)
		if err != nil {
			return err
		}
		payloadFields := map[string]any{
			"issue_uid": current.UID, "from_project_uid": source.UID,
			"from_short_id": current.ShortID, "to_project_uid": target.UID,
			"to_short_id": newShortID, "updated_at": updatedAt,
		}
		if len(commentDisplay) > 0 {
			payloadFields["comment_display_contributions"] = commentDisplay
		}
		var federated bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1)`, source.ID).Scan(&federated); err != nil {
			return err
		}
		if federated {
			movedIssue, err := scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id=$1`, current.ID))
			if err != nil {
				return err
			}
			snapshot, err := federationIssueSnapshotPayload(ctx, tx, movedIssue)
			if err != nil {
				return err
			}
			payloadFields["snapshot"] = jsontext.Value(snapshot)
		}
		payload, err := json.Marshal(payloadFields)
		if err != nil {
			return err
		}

		event, err := s.insertEventTx(ctx, tx, eventInsert{
			ProjectID: target.ID, ProjectUID: target.UID, ProjectName: target.Name,
			IssueID: &current.ID, IssueUID: &current.UID,
			Type: "issue.moved", Actor: input.Actor, Payload: string(payload),
		})
		if err != nil {
			return err
		}
		output.Issue, err = scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id = $1`, current.ID))
		output.Event = &event
		output.Events = []db.Event{event}
		output.EventID = event.ID
		output.NewShortID = newShortID
		output.NewRevision = newRevision
		return err
	}()
	return output, err
}

func rejectIssueMoveExternalRootIssueSyncTx(
	ctx context.Context,
	tx *sql.Tx,
	issueID int64,
	sourceProjectID int64,
	targetProjectID int64,
) error {
	var bindingID int64
	err := tx.QueryRowContext(ctx, `SELECT b.id
		FROM external_root_bindings b
		JOIN import_mappings m ON m.issue_id=b.issue_id
		JOIN issue_sync_bindings s ON s.project_id=$1 AND s.source_key=m.source
		WHERE b.issue_id=$2 AND b.active=1
		  AND m.project_id=$3 AND m.object_type='issue'
		LIMIT 1`, targetProjectID, issueID, sourceProjectID).Scan(&bindingID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return mapSQLError(err, nil)
	}
	return db.ErrExternalRootIssueSyncConflict
}

func issueMoveImportMappingCollisionsTx(
	ctx context.Context,
	tx *sql.Tx,
	issueID int64,
	sourceProjectID int64,
	targetProjectID int64,
) ([]db.ProjectMergeImportMappingCollision, error) {
	rows, err := tx.QueryContext(ctx, `SELECT source.source, source.external_id, source.object_type
FROM import_mappings source
JOIN issues source_issue ON source_issue.id = source.issue_id
WHERE source.issue_id = $2
  AND source.project_id = $3
  AND (
    EXISTS (
      SELECT 1 FROM import_mappings target
      WHERE target.project_id = $1
        AND target.source = source.source
        AND target.external_id = source.external_id
        AND target.object_type = source.object_type
    )
    OR EXISTS (
      SELECT 1 FROM federation_reset_import_mappings target
      WHERE target.owner_project_id = $1
        AND target.source = source.source
        AND target.external_id = source.external_id
        AND target.object_type = source.object_type
        AND target.issue_uid <> source_issue.uid
    )
  )
ORDER BY source.source, source.object_type, source.external_id
LIMIT 20`, targetProjectID, issueID, sourceProjectID)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	var collisions []db.ProjectMergeImportMappingCollision
	for rows.Next() {
		var collision db.ProjectMergeImportMappingCollision
		if err := rows.Scan(&collision.Source, &collision.ExternalID, &collision.ObjectType); err != nil {
			return nil, mapSQLError(err, nil)
		}
		collisions = append(collisions, collision)
	}
	return collisions, mapSQLError(rows.Err(), nil)
}
