package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrFederationHistoryHashConflict reports a live event with different content.
var ErrFederationHistoryHashConflict = errors.New("retained history conflicts with live event hash")

// FederationHistoryTransfer checkpoints an issue audit in hub event ID space.
// StartedAt distinguishes a new request from an in-flight page after a clear.
type FederationHistoryTransfer struct {
	ProjectID                  int64
	IssueUID                   string
	HorizonEventID             int64
	AcknowledgedThroughEventID int64
	Complete                   bool
	StartedAt                  string
}

// FederationHistoryEvent keeps the hub envelope outside the live event log.
type FederationHistoryEvent struct {
	EventUID    string
	HubEventID  int64
	ContentHash string
	Envelope    []byte
}

// FederationHistoryPage holds the checkpoint and a page of retained hub events.
type FederationHistoryPage struct {
	Transfer FederationHistoryTransfer
	Events   []FederationHistoryEvent
}

type historyStore interface {
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// ReadFederationHistory reads a checkpoint and its page in the same snapshot.
func ReadFederationHistory(ctx context.Context, s historyStore, projectID int64, issueUID string, after int64, limit int) (FederationHistoryPage, error) {
	var page FederationHistoryPage
	if after < 0 || limit < 1 || limit > 1000 {
		return page, fmt.Errorf("invalid federation history range")
	}
	rows, err := s.QueryContext(ctx, `SELECT t.horizon_event_id,t.acknowledged_through_event_id,t.complete,t.started_at,
 COALESCE(e.hub_event_id,0),COALESCE(e.event_uid,''),COALESCE(e.content_hash,''),COALESCE(e.envelope,'')
 FROM federation_history_transfers t
 JOIN issues i ON i.uid=t.issue_uid AND i.project_id=t.project_id
 LEFT JOIN federation_history_events e ON e.project_id=t.project_id AND e.issue_uid=t.issue_uid AND e.hub_event_id>$3
 WHERE t.project_id=$1 AND t.issue_uid=$2 ORDER BY e.hub_event_id LIMIT $4`, projectID, issueUID, after, limit)
	if err != nil {
		return page, err
	}
	defer func() { _ = rows.Close() }()
	t := &page.Transfer
	t.ProjectID, t.IssueUID = projectID, issueUID
	for rows.Next() {
		var e FederationHistoryEvent
		if err := rows.Scan(&t.HorizonEventID, &t.AcknowledgedThroughEventID, &t.Complete, &t.StartedAt, &e.HubEventID, &e.EventUID, &e.ContentHash, &e.Envelope); err != nil {
			return page, err
		}
		if e.HubEventID > 0 {
			page.Events = append(page.Events, e)
		}
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if t.StartedAt == "" {
		return page, ErrNotFound
	}
	return page, nil
}

// WriteFederationHistory starts an empty transfer or commits one page. A
// reset, detach or clear removes the checkpoint, so a late page cannot revive it.
func WriteFederationHistory(ctx context.Context, s historyStore, page FederationHistoryPage) error {
	t := page.Transfer
	if t.StartedAt == "" {
		if t.AcknowledgedThroughEventID != 0 || len(page.Events) > 0 {
			return ErrRemoteEventConflict
		}
		_, err := s.ExecContext(ctx, `INSERT INTO federation_history_transfers(project_id,issue_uid,horizon_event_id,complete,started_at)
  SELECT b.project_id,i.uid,b.replay_horizon_event_id,$4,$5 FROM federation_bindings b JOIN issues i ON i.project_id=b.project_id
  WHERE b.project_id=$1 AND i.uid=$2 AND b.replay_horizon_event_id=$3 AND b.role='spoke' AND b.enabled=1 AND b.relay_config IS NULL
  ON CONFLICT(project_id,issue_uid) DO NOTHING`, t.ProjectID, t.IssueUID, t.HorizonEventID, boolIntHistory(t.HorizonEventID <= 1), time.Now().UTC().Format(time.RFC3339Nano))
		return err
	}
	tx, err := s.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	last := t.AcknowledgedThroughEventID
	for _, e := range page.Events {
		if e.HubEventID <= last || e.HubEventID >= t.HorizonEventID || e.EventUID == "" || e.ContentHash == "" {
			return ErrRemoteEventConflict
		}
		last = e.HubEventID
	}
	result, err := tx.ExecContext(ctx, `UPDATE federation_history_transfers SET acknowledged_through_event_id=$1,complete=$2
 WHERE project_id=$3 AND issue_uid=$4 AND started_at=$5 AND acknowledged_through_event_id=$6 AND complete=0 AND horizon_event_id=$7
 AND EXISTS(SELECT 1 FROM federation_bindings b JOIN issues i ON b.project_id=i.project_id
 WHERE b.project_id=$3 AND i.uid=$4 AND b.replay_horizon_event_id=$7 AND b.enabled=1)`,
		last, boolIntHistory(t.Complete), t.ProjectID, t.IssueUID, t.StartedAt, t.AcknowledgedThroughEventID, t.HorizonEventID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrRemoteEventConflict
	}
	for _, e := range page.Events {
		var hash string
		err = tx.QueryRowContext(ctx, `SELECT content_hash FROM events WHERE uid=$1`, e.EventUID).Scan(&hash)
		if err == nil && hash != e.ContentHash {
			return ErrFederationHistoryHashConflict
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO federation_history_events(project_id,issue_uid,event_uid,hub_event_id,content_hash,envelope)
   VALUES($1,$2,$3,$4,$5,$6)`, t.ProjectID, t.IssueUID, e.EventUID, e.HubEventID, e.ContentHash, string(e.Envelope)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func boolIntHistory(b bool) int {
	if b {
		return 1
	}
	return 0
}

// DeleteFederationHistory clears the checkpoint and cascades to audit rows.
func DeleteFederationHistory(ctx context.Context, s historyStore, projectID int64, issueUID string) (int64, error) {
	r, err := s.ExecContext(ctx, `DELETE FROM federation_history_transfers WHERE project_id=$1 AND issue_uid=$2`, projectID, issueUID)
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}
