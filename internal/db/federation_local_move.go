package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// LocallyMovedIssue is an issue that left a project for another local project
// while neither was federated. No hub knows about the move.
type LocallyMovedIssue struct {
	UID         string
	ShortID     string
	Title       string
	ProjectName string
	projectUID  string
}

// federationMovedAwayMark is the acknowledgement value for events that stay
// unpublished because their issue moved away locally. Unlike "1" it does not
// claim that the hub has them, and unlike "local" it does not block moves.
const federationMovedAwayMark = "moved"

// isLocalMove reports whether a move was made outside federation. Moves from a
// federated project always carry the issue snapshot that hubs require.
func isLocalMove(payload string) bool {
	snapshot, ok := PayloadMap(jsontext.Value(payload))["snapshot"]
	return !ok || strings.TrimSpace(string(snapshot)) == "null"
}

// federationLocalMoveHolds reports whether holderID keeps an issue that
// projectID's hub stream claims. A local move put the issue there, so the hub's
// copy must not take it back. Two direct spokes of one hub exchange moves
// through that hub instead.
func federationLocalMoveHolds(ctx context.Context, tx MoveQuery, issueUID string, holderID, projectID int64) (bool, error) {
	var payload string
	// The arithmetic keeps SQLite on the issue's history instead of every move
	// into the project.
	err := tx.QueryRowContext(ctx, `SELECT payload FROM events
 WHERE issue_uid=$1 AND project_id+0=$2 AND type='issue.moved' ORDER BY id DESC LIMIT 1`, issueUID, holderID).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !isLocalMove(payload) {
		return false, nil
	}
	shared, err := sameNativeHub(ctx, tx, holderID, projectID)
	return !shared, err
}

func sameNativeHub(ctx context.Context, tx MoveQuery, a, b int64) (bool, error) {
	first, err := federationNativeHubOrigin(ctx, tx, a)
	if err != nil || first == "" {
		return false, err
	}
	second, err := federationNativeHubOrigin(ctx, tx, b)
	return first == second, err
}

// ListLocallyMovedIssues lists the issues that a sync of projectID leaves in
// the local project that holds them now, limited to projects the caller may see.
func ListLocallyMovedIssues(ctx context.Context, tx *sql.Tx, projectID int64) ([]LocallyMovedIssue, error) {
	held, err := locallyMovedIssues(ctx, tx, projectID)
	if err != nil {
		return nil, err
	}
	var issues []LocallyMovedIssue
	for _, item := range held {
		if !item.deleted && ProjectAttributionVisible(ctx, item.projectUID) {
			issues = append(issues, item.LocallyMovedIssue)
		}
	}
	return issues, nil
}

type heldIssue struct {
	LocallyMovedIssue
	holderID int64
	payload  string
	deleted  bool
}

func locallyMovedIssues(ctx context.Context, tx *sql.Tx, projectID int64) ([]heldIssue, error) {
	rows, err := tx.QueryContext(ctx, `SELECT i.uid,i.short_id,i.title,i.deleted_at IS NOT NULL,p.id,p.uid,p.name,m.payload
 FROM projects p
 JOIN events m ON m.project_id=p.id AND m.type='issue.moved'
 JOIN issues i ON i.uid=m.issue_uid AND i.project_id=p.id
 WHERE p.id<>$1 AND EXISTS(SELECT 1 FROM events h WHERE h.issue_uid=i.uid AND h.project_id=$1)
 AND NOT EXISTS(SELECT 1 FROM events later WHERE later.issue_uid=i.uid AND later.project_id+0=p.id
 AND later.type='issue.moved' AND later.id>m.id)
 ORDER BY p.name,i.id`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list locally moved issues: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var items []heldIssue
	for rows.Next() {
		var item heldIssue
		if err := rows.Scan(&item.UID, &item.ShortID, &item.Title, &item.deleted, &item.holderID, &item.projectUID, &item.ProjectName, &item.payload); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	shared := map[int64]bool{}
	for _, item := range items {
		if _, known := shared[item.holderID]; known {
			continue
		}
		if shared[item.holderID], err = sameNativeHub(ctx, tx, item.holderID, projectID); err != nil {
			return nil, err
		}
	}
	return slices.DeleteFunc(items, func(item heldIssue) bool {
		return !isLocalMove(item.payload) || shared[item.holderID]
	}), nil
}

// WithholdLocallyMovedIssueEvents keeps a rejoining project from publishing
// edits it made to an issue before the issue moved to another local project.
// It runs when the binding is created: a joined project cannot exchange issues
// with a local one, so the set holds until the project leaves.
func WithholdLocallyMovedIssueEvents(ctx context.Context, tx *sql.Tx, projectID int64, origin string) error {
	var prefix string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&prefix); err != nil {
		return err
	}
	prefix = FederationAcknowledgedEventPrefix + prefix + "."
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key>=$1 AND key<$2 AND substr(key,1,length($1))=$1 AND value=$3`,
		prefix, prefix+"z", federationMovedAwayMark); err != nil {
		return fmt.Errorf("clear withheld events: %w", err)
	}
	held, err := locallyMovedIssues(ctx, tx, projectID)
	if err != nil {
		return err
	}
	for _, item := range held {
		//nolint:gosec // G202: only the fixed event type list is concatenated; values are bound.
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) SELECT $1 || e.uid,$2 FROM events e
 JOIN federation_bindings b ON b.project_id=e.project_id
 WHERE e.issue_uid=$3 AND e.project_id=$4 AND e.origin_instance_uid=$5 AND e.id>b.push_cursor_event_id
 AND e.type IN (`+FederationPushEventTypesSQL()+`) ON CONFLICT(key) DO NOTHING`,
			prefix, federationMovedAwayMark, item.UID, projectID, origin); err != nil {
			return fmt.Errorf("withhold events of moved issue: %w", err)
		}
	}
	return nil
}

// ReplicaIssueHeldLocally reports whether an issue belongs to the hub stream of
// the replica streamUID and only a local move took it out of that project. The
// stream then carries the hub's copy, not the one this instance keeps.
func ReplicaIssueHeldLocally(ctx context.Context, q MoveQuery, issueUID, streamUID string) (bool, error) {
	var holderID, streamID int64
	err := q.QueryRowContext(ctx, `SELECT i.project_id,p.id FROM projects p
 JOIN federation_bindings b ON b.project_id=p.id AND b.role='spoke'
 JOIN issues i ON i.uid=$1 AND i.project_id<>p.id
 WHERE p.uid=$2`, issueUID, streamUID).Scan(&holderID, &streamID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return federationLocalMoveHolds(ctx, q, issueUID, holderID, streamID)
}
