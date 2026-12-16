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

	checkReceiptIndexPlan(t, upgraded, project.ID, "issue.closed", "idx_events_close_idempotency", since)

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

func checkReceiptIndexPlan(t *testing.T, upgraded *pgstore.Store, projectID int64, eventType, index string, since time.Time) {
	t.Helper()
	ctx := t.Context()
	query, err := pgstore.ProjectIssueMutationIdempotencyQueryForTest(eventType)
	require.NoError(t, err)
	conn, err := upgraded.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	lookup := capturedQuietPollQuery{query: query, args: []any{projectID, "new-key", since.UTC().Format("2006-01-02T15:04:05.000Z")}}
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		plan := explainPreparedPlan(t, conn, "receipt_"+mode, mode, lookup)
		require.False(t, plan.hasExecutedSeqScan("events"), "%s: a new key must not scan events", mode)
		assert.Contains(t, executedIndexNames(plan), index, "%s: a new key must be checked through the receipt index", mode)
		assert.NotContains(t, executedIndexNames(plan), "events_pkey", "%s: a new key must not walk event ids", mode)
		assert.NotContains(t, executedIndexNames(plan), "idx_events_project", "%s: a new key must not walk the project's events", mode)
		assert.LessOrEqual(t, plan.visitedEvents(), float64(1), "%s: a new key must not read project history", mode)
	}
}

// Local claims write 64-character digests. Only replicated assignment
// payloads can supply keys as long as the 8 KiB fixture below. Upgrading
// must preserve exact matches even when the indexed prefixes collide.
func TestAssignmentIdempotencyIndexMigrationUpgradeVersion62(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "assignment_upgrade"
	config := pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "assignment-upgrade")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Work", Author: "worker"})
	require.NoError(t, err)
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	stampSchemaVersion(ctx, t, admin, schema, "62")
	key := incompressibleKey(t, 8192)
	seedProjectHistory(t, store, project, 3000)
	for _, suffix := range []string{"a", "b"} {
		eventUID, err := uid.New()
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `INSERT INTO events(
uid,origin_instance_uid,project_id,project_name,issue_id,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash
) VALUES ($1,$2,$3,$4,$5,$6,'issue.assigned','worker',$7,1,0,$8)`,
			eventUID, store.InstanceUID(), project.ID, project.Name, issue.ID, issue.UID,
			fmt.Sprintf(`{"owner":"worker","idempotency_key":"%s","idempotency_fingerprint":"%s"}`, key+suffix, suffix), strings.Repeat("a", 64))
		require.NoError(t, err)
	}
	require.NoError(t, store.Close())
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	since := time.Now().Add(-time.Hour)
	match, err := upgraded.LookupIssueMutationIdempotency(ctx, project.ID, "issue.assigned", key+"a", since)
	require.NoError(t, err)
	require.NotNil(t, match)
	require.Equal(t, issue.UID, match.IssueUID)
	require.Equal(t, "a", match.Fingerprint)
	miss, err := upgraded.LookupIssueMutationIdempotency(ctx, project.ID, "issue.assigned", key+"c", since)
	require.NoError(t, err)
	require.Nil(t, miss)
	checkReceiptIndexPlan(t, upgraded, project.ID, "issue.assigned", "idx_events_assignment_idempotency", since)
}
