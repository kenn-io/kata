package pgstore_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/uid"
)

// dropSchema62CloseIdempotencyIndex removes the index schema 62 added.
func dropSchema62CloseIdempotencyIndex(ctx context.Context, t *testing.T, admin *sql.DB, schema string) {
	t.Helper()
	_, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %s.idx_events_close_idempotency`, schema)) // #nosec G201 -- schema is a fixed test identifier.
	require.NoError(t, err)
}

// closeIdempotencyIndex returns the definition of idx_events_close_idempotency
// in schema, or "" when the schema has none.
func closeIdempotencyIndex(ctx context.Context, t *testing.T, admin *sql.DB, schema string) string {
	t.Helper()
	var definition string
	err := admin.QueryRowContext(ctx, `SELECT COALESCE(max(replace(indexdef,$1||'.','')),'') FROM pg_indexes WHERE schemaname=$1 AND indexname='idx_events_close_idempotency'`, schema).Scan(&definition)
	require.NoError(t, err)
	return definition
}

// Contract: schema 61 upgrades to 62 by adding the partial index on keyed
// close events, matching a fresh install. The upgrade accepts any key schema
// 61 stored, however long, and a close receipt written before it is still
// found by its key. The project-scoped key lookup that every keyed close runs
// reads that index, under custom and cached generic plans, instead of the
// project's history.
func TestCloseIdempotencyIndexMigrationUpgradeVersion61(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "close_idempotency_upgrade"
	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "close-key-upgrade")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Closed with a key", Author: "worker"})
	require.NoError(t, err)
	_, _, changed, err := store.CloseIssueGuarded(ctx, db.CloseIssueParams{
		IssueID: issue.ID, ExpectedProjectID: project.ID, Reason: "done", Actor: "worker",
		Message:        "closed before the upgrade with a retry key",
		Evidence:       []db.Evidence{{Type: "commit", SHA: "abcdef1"}},
		IdempotencyKey: "retry-key", IdempotencyFingerprint: "fingerprint",
	})
	require.NoError(t, err)
	require.True(t, changed)
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	stampSchemaVersion(ctx, t, admin, schema, "61")
	require.Empty(t, closeIdempotencyIndex(ctx, t, admin, schema))
	// Schema 61 accepted keys of any length. One too long for a B-tree entry,
	// and incompressible, must not stop the upgrade.
	longKey := incompressibleKey(t, 8192)
	longIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Closed with a long key", Author: "worker"})
	require.NoError(t, err)
	_, _, changed, err = store.CloseIssueGuarded(ctx, db.CloseIssueParams{
		IssueID: longIssue.ID, ExpectedProjectID: project.ID, Reason: "done", Actor: "worker",
		Message:        "closed under schema 61 with a long retry key",
		Evidence:       []db.Evidence{{Type: "commit", SHA: "abcdef2"}},
		IdempotencyKey: longKey, IdempotencyFingerprint: "long-fingerprint",
	})
	require.NoError(t, err)
	require.True(t, changed)
	seedProjectHistory(t, store, project, 3000)
	require.NoError(t, store.Close())

	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, db.CurrentSchemaVersion(), version)
	since := time.Now().Add(-time.Hour)
	match, err := upgraded.LookupIssueMutationIdempotency(ctx, project.ID, "issue.closed", "retry-key", since)
	require.NoError(t, err)
	require.NotNil(t, match)
	assert.Equal(t, issue.ID, match.IssueID)
	assert.Equal(t, "fingerprint", match.Fingerprint)

	longMatch, err := upgraded.LookupIssueMutationIdempotency(ctx, project.ID, "issue.closed", longKey, since)
	require.NoError(t, err)
	require.NotNil(t, longMatch)
	assert.Equal(t, longIssue.ID, longMatch.IssueID)
	newIssue, _, err := upgraded.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Closed after the upgrade", Author: "worker"})
	require.NoError(t, err)
	_, _, changed, err = upgraded.CloseIssueGuarded(ctx, db.CloseIssueParams{
		IssueID: newIssue.ID, ExpectedProjectID: project.ID, Reason: "done", Actor: "worker",
		Message:        "closed under schema 62 with a long retry key",
		Evidence:       []db.Evidence{{Type: "commit", SHA: "abcdef3"}},
		IdempotencyKey: incompressibleKey(t, 8192), IdempotencyFingerprint: "new-fingerprint",
	})
	require.NoError(t, err)
	require.True(t, changed)

	checkReceiptIndexPlan(t, upgraded, project, "issue.closed", "idx_events_close_idempotency", since)

	fresh, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "close_idempotency_fresh", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fresh.Close() })
	migrated := closeIdempotencyIndex(ctx, t, admin, schema)
	assert.Equal(t, closeIdempotencyIndex(ctx, t, admin, "close_idempotency_fresh"), migrated, "migrated and fresh schemas must agree")
	assert.Contains(t, migrated, `"left"(`)
	assert.Contains(t, migrated, "WHERE ((type = 'issue.closed'::text)")
}

// executedIndexNames lists the indexes an executed plan read, including the
// Bitmap Index Scan beneath a Bitmap Heap Scan, which names no relation.
func executedIndexNames(plan federationPagePlan) []string {
	var names []string
	if plan.IndexName != "" && plan.Loops > 0 {
		names = append(names, plan.IndexName)
	}
	for _, child := range plan.Plans {
		names = append(names, executedIndexNames(child)...)
	}
	return names
}

// incompressibleKey returns a random hex key of n characters.
func incompressibleKey(t *testing.T, n int) string {
	t.Helper()
	raw := make([]byte, n/2)
	_, err := rand.Read(raw)
	require.NoError(t, err)
	return hex.EncodeToString(raw)
}

// seedProjectHistory adds a busy project's history: mostly metadata updates,
// with every thirtieth event a close under its own key.
func seedProjectHistory(t *testing.T, store *pgstore.Store, project db.Project, count int) {
	t.Helper()
	args := make([]any, 0, count*10)
	values := make([]string, 0, count)
	contentHash := strings.Repeat("b", 64)
	for i := range count {
		eventUID, err := uid.New()
		require.NoError(t, err)
		eventType, payload := "issue.metadata_updated", `{"metadata":{}}`
		if i%30 == 0 {
			eventType, payload = "issue.closed", fmt.Sprintf(`{"reason":"done","idempotency_key":"seed-%d"}`, i)
		}
		args = append(args, eventUID, store.InstanceUID(), project.ID, project.Name,
			eventType, "worker", payload, int64(i+1), int64(0), contentHash)
		first := len(args) - 9
		values = append(values, fmt.Sprintf("($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
			first, first+1, first+2, first+3, first+4, first+5, first+6, first+7, first+8, first+9))
	}
	_, err := store.ExecContext(t.Context(), `INSERT INTO events(
uid,origin_instance_uid,project_id,project_name,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash
) VALUES `+strings.Join(values, ","), args...)
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), `ANALYZE events`)
	require.NoError(t, err)
}

func checkReceiptIndexPlan(t *testing.T, upgraded *pgstore.Store, project db.Project, eventType, index string, since time.Time) {
	t.Helper()
	ctx := t.Context()
	var query string
	args := []any{project.ID, "new-key"}
	switch eventType {
	case "project.next_claim_resolved":
		query = pgstore.NextClaimReceiptQueryForTest
		args = append(args, project.UID, since.UTC().Format("2006-01-02T15:04:05.000Z"))
	case "expired empty receipts":
		query = pgstore.ExpiredNextClaimsForTest
		args = []any{project.ID, since.UTC().Format("2006-01-02T15:04:05.000Z"), db.NextClaimPruneBatch}
	case "project.author_rewritten":
		query = pgstore.NextClaimOwnerUnchangedQueryForTest
		args = []any{project.UID, "worker", 1}
	default:
		var err error
		query, err = pgstore.ProjectIssueMutationIdempotencyQueryForTest(eventType)
		require.NoError(t, err)
		args = append(args, since.UTC().Format("2006-01-02T15:04:05.000Z"))
	}
	tx, err := upgraded.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	if eventType != "issue.closed" {
		// On the tiny schema 63 fixture a sequential scan is cheaper. Check
		// which index can serve the query without changing other connections.
		_, err = tx.ExecContext(ctx, "SET LOCAL enable_seqscan = off")
		require.NoError(t, err)
	}
	lookup := capturedQuietPollQuery{query: query, args: args}
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		plan := explainPreparedPlan(t, tx, "receipt_"+mode, mode, lookup)
		assert.False(t, plan.hasExecutedSeqScan("events"), "%s: lookup must not scan events", mode)
		assert.Contains(t, executedIndexNames(plan), index, "%s: lookup must use its partial index", mode)
		assert.NotContains(t, executedIndexNames(plan), "events_pkey", "%s: lookup must not walk event ids", mode)
		assert.NotContains(t, executedIndexNames(plan), "idx_events_project", "%s: lookup must not walk the project's events", mode)
		assert.LessOrEqual(t, plan.visitedEvents(), float64(1), "%s: lookup must not read project history", mode)
	}
}

// Long keys with identical indexed prefixes must remain distinct.
func TestNextClaimReceiptIndexMigrationUpgradeVersion62(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "receipt_upgrade"
	config := pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "receipt-upgrade")
	require.NoError(t, err)
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	stampSchemaVersion(ctx, t, admin, schema, "62")
	key := incompressibleKey(t, 8192)
	for _, suffix := range []string{"a", "b"} {
		eventUID, err := uid.New()
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `INSERT INTO events(
uid,origin_instance_uid,project_id,project_name,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash
) VALUES ($1,$2,$3,$4,'project.next_claim_resolved','worker',$5,1,0,$6)`,
			eventUID, store.InstanceUID(), project.ID, project.Name,
			fmt.Sprintf(`{"version":1,"project_uid":"%s","idempotency_key":"%s","idempotency_fingerprint":"%s"}`, project.UID, key+suffix, suffix), strings.Repeat("a", 64))
		require.NoError(t, err)
	}
	require.NoError(t, store.Close())
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	for _, suffix := range []string{"a", "b"} {
		var payload, actor, origin string
		require.NoError(t, upgraded.QueryRowContext(ctx, pgstore.NextClaimReceiptQueryForTest, project.ID, key+suffix, project.UID, "2000-01-01T00:00:00.000Z").Scan(&payload, &actor, &origin))
		require.Equal(t, "worker", actor)
		require.Equal(t, upgraded.InstanceUID(), origin)
		require.Contains(t, payload, `"idempotency_fingerprint":"`+suffix+`"`)
	}
	checkReceiptIndexPlan(t, upgraded, project, "project.next_claim_resolved", "idx_events_next_claim_receipt", time.Time{})
	checkReceiptIndexPlan(t, upgraded, project, "expired empty receipts", "idx_events_next_claim_empty", time.Time{})
	checkReceiptIndexPlan(t, upgraded, project, "project.author_rewritten", "idx_events_author_rewrite", time.Time{})
}
