package db

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/kata/internal/uid"
)

// ErrEvidenceTargetUnavailable reports a duplicate or superseding issue that
// was deleted or purged after the close request validated it.
var ErrEvidenceTargetUnavailable = errors.New("evidence target issue is no longer available")

// ErrEvidenceTargetChanged reports that an issue which the close points to,
// directly or through other closed issues, changed after request validation.
var ErrEvidenceTargetChanged = errors.New("evidence target issue changed")

// IssueRevision is the revision of an issue that a caller has read.
type IssueRevision struct {
	IssueID  int64
	Revision int64
}

// CheckEvidenceTargetsTx rechecks resolved duplicate-of and superseded-by
// targets inside the close transaction. A target may move or disappear after
// request validation; its current project must still be authorized. The issues in
// chain must be unchanged, because the caller followed them to rule out a loop.
func CheckEvidenceTargetsTx(ctx context.Context, tx Transaction, evidence []Evidence, chain []IssueRevision) error {
	for _, seen := range chain {
		var revision int64
		err := tx.QueryRowContext(ctx, `SELECT revision FROM issues WHERE id=$1`, seen.IssueID).Scan(&revision)
		if errors.Is(err, sql.ErrNoRows) || err == nil && revision != seen.Revision {
			return ErrEvidenceTargetChanged
		}
		if err != nil {
			return err
		}
	}
	for _, item := range evidence {
		if item.Type != "duplicate-of" && item.Type != "superseded-by" || !uid.Valid(item.IssueRef) {
			continue
		}
		var projectUID string
		var deleted bool
		err := tx.QueryRowContext(ctx, `SELECT p.uid, i.deleted_at IS NOT NULL FROM issues i
 JOIN projects p ON p.id=i.project_id WHERE i.uid=$1`, item.IssueRef).Scan(&projectUID, &deleted)
		if errors.Is(err, sql.ErrNoRows) || err == nil && deleted {
			return ErrEvidenceTargetUnavailable
		}
		if err != nil {
			return err
		}
		if err := CheckProjectAccessTransaction(ctx, tx, projectUID); err != nil {
			return err
		}
	}
	return nil
}
