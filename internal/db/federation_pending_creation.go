package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"

	"go.kenn.io/kata/internal/uid"
)

// ClearFederationPendingCreationForEventTx removes local creation intent for a
// refused or deliberately skipped event. The event itself remains retained for
// rejoin history; only the optimistic UI label is cleared.
func ClearFederationPendingCreationForEventTx(ctx context.Context, tx *sql.Tx, projectID, eventID int64, reset func(context.Context, Transaction, int64) error) error {
	var eventUID, projectUID, eventType, actor, contentHash, payload string
	var issueUID sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT e.uid,p.uid,e.type,e.actor,e.content_hash,e.payload,e.issue_uid
		FROM events e JOIN projects p ON p.id=e.project_id
		WHERE e.project_id=$1 AND e.id=$2`, projectID, eventID).
		Scan(&eventUID, &projectUID, &eventType, &actor, &contentHash, &payload, &issueUID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var issue *string
	if issueUID.Valid {
		issue = &issueUID.String
	}
	return clearFederationPendingCreationForRemoteEventTx(ctx, tx, RemoteEvent{
		EventUID: eventUID, OriginInstanceUID: "", ProjectUID: projectUID,
		IssueUID: issue, Type: eventType, Actor: actor, ContentHash: contentHash,
		Payload: jsontext.Value(payload),
	}, projectID, reset)
}

// ClearFederationPendingCreationForEventUIDsTx is the batch counterpart used
// by quarantine skip, whose durable record stores event UIDs rather than IDs.
func ClearFederationPendingCreationForEventUIDsTx(ctx context.Context, tx *sql.Tx, projectID int64, eventUIDs []string, reset func(context.Context, Transaction, int64) error) error {
	for _, eventUID := range eventUIDs {
		var eventID int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM events WHERE project_id=$1 AND uid=$2`, projectID, eventUID).Scan(&eventID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if err := ClearFederationPendingCreationForEventTx(ctx, tx, projectID, eventID, reset); err != nil {
			return err
		}
	}
	return nil
}

func clearFederationPendingCreationForRemoteEventTx(ctx context.Context, tx *sql.Tx, event RemoteEvent, projectID int64, reset func(context.Context, Transaction, int64) error) error {
	_, refs, err := EventCreationProvenance(event)
	if err != nil {
		// Non-creation and older malformed payloads cannot have a dependable
		// pending key. Keep the quarantine/keep mutation itself usable.
		return nil
	}
	deleted := false
	for _, ref := range refs {
		if !uid.Valid(ref.ProjectUID) || !uid.Valid(ref.EntityUID) {
			continue
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, PendingCreationMetadataPrefix+ref.ProjectUID+"."+ref.Kind+"."+ref.EntityUID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		deleted = deleted || n > 0
	}
	if deleted {
		return reset(ctx, tx, projectID)
	}
	return nil
}
