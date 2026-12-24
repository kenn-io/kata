package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// SaveFederationRecurrences keeps spoke-only links across separately committed
// replay batches. A second reset can arrive before the first replay finishes.
func SaveFederationRecurrences(ctx context.Context, tx *sql.Tx, projectID int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO meta(key, value)
 SELECT 'federation_recurrence.' || i.uid, r.uid || ':' || COALESCE(i.occurrence_key, '')
 FROM issues i JOIN recurrences r ON r.id=i.recurrence_id
 WHERE i.project_id=$1
 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, projectID)
	return err
}

// RestoreFederationRecurrence consumes a link only when replay recreates its issue.
func RestoreFederationRecurrence(ctx context.Context, tx *sql.Tx, projectID, issueID int64, issueUID string) error {
	var link string
	err := tx.QueryRowContext(ctx, `DELETE FROM meta WHERE key=$1 RETURNING value`, "federation_recurrence."+issueUID).Scan(&link)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	rule, occurrence, ok := strings.Cut(link, ":")
	if !ok {
		return fmt.Errorf("invalid recurrence link for issue %s", issueUID)
	}
	_, err = tx.ExecContext(ctx, `UPDATE issues SET recurrence_id=r.id, occurrence_key=NULLIF($1,'')
 FROM recurrences r WHERE issues.id=$2 AND r.project_id=$3 AND r.uid=$4`, occurrence, issueID, projectID, rule)
	return err
}
