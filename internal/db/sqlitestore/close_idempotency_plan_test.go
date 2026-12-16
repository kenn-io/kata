package sqlitestore_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

// Contract: a keyed close checks its key across the project before it writes.
// That lookup must find receipts through a partial index on keyed events of
// that type rather than read every event in the project, which on a large
// project outlasted the client's response timeout.
func TestProjectIssueMutationIdempotencyLookupUsesPartialIndex(t *testing.T) {
	ctx := t.Context()
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "close-key-plan")
	require.NoError(t, err)
	since := time.Now().Add(-time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")
	for eventType, index := range map[string]string{
		"issue.created":               "idx_events_idempotency",
		"issue.closed":                "idx_events_close_idempotency",
		"project.next_claim_resolved": "idx_events_next_claim_receipt",
		"expired empty receipts":      "idx_events_next_claim_empty",
		"project.author_rewritten":    "idx_events_author_rewrite",
	} {
		args := []any{project.ID, "retry-key"}
		var query string
		switch eventType {
		case "project.next_claim_resolved":
			query = sqlitestore.NextClaimReceiptQueryForTest
			args = append(args, project.UID, since)
		case "expired empty receipts":
			query = sqlitestore.ExpiredNextClaimsForTest
			args = []any{project.ID, since, db.NextClaimPruneBatch}
		case "project.author_rewritten":
			query = sqlitestore.NextClaimOwnerUnchangedQueryForTest
			args = []any{project.UID, "worker", 1}
		default:
			query, err = sqlitestore.ProjectIssueMutationIdempotencyQueryForTest(eventType)
			require.NoError(t, err)
			args = append(args, since)
		}
		rows, err := store.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		require.NoError(t, err)
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
			plan = append(plan, detail)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		require.Contains(t, strings.Join(plan, "\n"), "SEARCH e USING INDEX "+index, eventType)
	}
	_, err = sqlitestore.ProjectIssueMutationIdempotencyQueryForTest("issue.updated")
	require.Error(t, err, "only receipt-bearing event types may reach the statement")
}
