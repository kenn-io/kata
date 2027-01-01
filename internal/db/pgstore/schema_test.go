package pgstore_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"sort"
	"testing"
	"time"

	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

func TestSchemaBootstrapRejectsExtensionsOutsidePublic(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}

	for _, extension := range []string{"unaccent", "vector"} {
		t.Run(extension, func(t *testing.T) {
			ctx := t.Context()
			dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
			t.Cleanup(cleanup)

			admin, err := sql.Open("pgx", dsn)
			require.NoError(t, err)
			t.Cleanup(func() { _ = admin.Close() })

			_, err = admin.ExecContext(ctx, `CREATE SCHEMA extension_source`)
			require.NoError(t, err)
			_, err = admin.ExecContext(ctx,
				`CREATE EXTENSION `+extension+` WITH SCHEMA extension_source`)
			require.NoError(t, err)

			store, err := pgstore.Open(ctx, dsn)
			if store != nil {
				t.Cleanup(func() { _ = store.Close() })
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), fmt.Sprintf(
				`postgres extension %q is installed in schema "extension_source"; move it to "public" before installing kata`,
				extension))

			var installedSchema string
			err = admin.QueryRowContext(ctx, `
				SELECT n.nspname
				  FROM pg_extension e
				  JOIN pg_namespace n ON n.oid = e.extnamespace
				 WHERE e.extname = $1`, extension).Scan(&installedSchema)
			require.NoError(t, err)
			assert.Equal(t, "extension_source", installedSchema)

			var kataSchemaExists bool
			err = admin.QueryRowContext(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM pg_namespace WHERE nspname = 'kata'
				)`).Scan(&kataSchemaExists)
			require.NoError(t, err)
			assert.False(t, kataSchemaExists, "failed bootstrap must roll back the Kata schema")
		})
	}
}

// expectedTables enumerates the structural surface the baseline migration must produce.
// Full constraint/index name parity with sqlitestore belongs in the later
// conformance suite; this test pins the baseline acceptance subset.
var expectedTables = []string{
	"cron_jobs", "cron_workflows", "cron_runs", "mcp_event_subscriptions",
	"federation_embedding_artifacts",
	"federation_relay_outbox", "federation_relay_inbox", "federation_relay_cursors",
	"federation_root_keys", "federation_event_provenance", "federation_entity_provenance",
	"teams", "team_memberships", "project_access_policies", "project_access_teams", "cron_access_policies", "cron_access_teams",
	"api_tokens",
	"comments",
	"events",
	"external_field_mappings",
	"external_field_states",
	"external_root_bindings",
	"federation_bindings",
	"federation_enrollments",
	"federation_quarantine",
	"federation_reset_import_mappings",
	"federation_sync_status",
	"import_mappings",
	"issue_claims",
	"issue_labels",
	"issues",
	"issues_search",
	"links",
	"meta",
	"pending_claim_requests",
	"project_aliases",
	"project_purge_log",
	"projects",
	"purge_log",
	"recurrences",
}

// expectedTriggers lists the named triggers that must exist after bootstrap.
// Counts the SQLite RAISE(ABORT, ...) ports + the FTS sync triggers, omitting
// the FK CASCADE that replaces SQLite's issue-delete FTS trigger.
var expectedTriggers = []string{
	// UID consistency on links.
	"trg_links_uid_consistency_insert",
	"trg_links_uid_consistency_update",
	// UID immutability.
	"trg_projects_uid_immutable",
	"trg_issues_uid_immutable",
	// FTS sync.
	"issues_search_after_issue_insert",
	"issues_search_after_issue_update",
}

// expectedFKCounts pins the per-table foreign-key counts. The conformance
// suite should compare names too; this subset checks arity so a missing FK is
// caught without forcing name parity.
var expectedFKCounts = map[string]int{
	"teams": 0, "team_memberships": 1, "project_access_policies": 1, "project_access_teams": 2, "cron_access_policies": 1, "cron_access_teams": 2,
	"project_aliases":                  1, // -> projects
	"recurrences":                      1, // -> projects (CASCADE)
	"issues":                           2, // -> projects, -> recurrences
	"comments":                         1, // -> issues
	"links":                            2, // -> issues x2 (project-independent edges, storage v16)
	"issue_labels":                     1, // -> issues
	"events":                           3, // -> projects, -> issues, -> issues (related)
	"federation_bindings":              1, // -> projects
	"federation_sync_status":           1, // -> projects
	"federation_quarantine":            1, // -> projects
	"federation_reset_import_mappings": 2, // -> projects (project_id, owner_project_id)
	"federation_enrollments":           2, // -> projects, api_tokens
	"federation_relay_outbox":          1,
	"federation_relay_inbox":           1,
	"federation_relay_cursors":         1,
	"issue_claims":                     2, // -> projects, -> issues
	"pending_claim_requests":           2, // -> projects, -> issues
	"issues_search":                    1, // -> issues (CASCADE)
	"import_mappings":                  4, // -> projects, issues, comments, links
	"external_root_bindings":           3, // -> projects, issues, import_mappings
	"external_field_states":            2, // -> external_root_bindings, external_field_mappings
}

// TestSchema_BaselineMatchesExpectedSurface opens a real PG and asserts the
// structural surface (tables, named triggers, idempotency
// UNIQUE index, FTS GIN index, per-table FK counts) matches the v12 baseline.
// The conformance suite should lift the bar to byte-level constraint-name parity.
func TestSchema_BaselineMatchesExpectedSurface(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)

	s, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	// --- tables ---
	got := queryStrings(t, s, `
		SELECT table_name
		  FROM information_schema.tables
		 WHERE table_schema = current_schema()
		   AND table_type = 'BASE TABLE'
		 ORDER BY table_name`)
	sort.Strings(got)
	for _, want := range expectedTables {
		assert.Contains(t, got, want, "missing table %q", want)
	}
	bindingColumns := queryStrings(t, s, `
		SELECT column_name
		  FROM information_schema.columns
		 WHERE table_schema = current_schema()
		   AND table_name = 'federation_bindings'
		 ORDER BY column_name`)
	assert.Contains(t, bindingColumns, "bound_actor")
	assert.Contains(t, bindingColumns, "allow_insecure")
	commentColumns := queryStrings(t, s, `
		SELECT column_name
		  FROM information_schema.columns
		 WHERE table_schema = current_schema()
		   AND table_name = 'comments'
		 ORDER BY ordinal_position`)
	assert.Equal(t, []string{"id", "uid", "issue_id", "author", "body", "created_at", "teammate", "reply_to_uid", "reply_kind", "edited_at", "tsv", "body_fold"}, commentColumns)
	var teammateNullable string
	require.NoError(t, s.QueryRowContext(ctx, `
		SELECT is_nullable
		  FROM information_schema.columns
		 WHERE table_schema = current_schema()
		   AND table_name = 'comments'
		   AND column_name = 'teammate'`).Scan(&teammateNullable))
	assert.Equal(t, "YES", teammateNullable)

	// --- triggers ---
	gotTriggers := queryStrings(t, s, `
		SELECT trigger_name
		  FROM information_schema.triggers
		 WHERE trigger_schema = current_schema()`)
	// information_schema.triggers double-counts triggers that fire for
	// INSERT OR UPDATE OR DELETE (one row per event); de-dup for the
	// presence check.
	seen := map[string]struct{}{}
	for _, n := range gotTriggers {
		seen[n] = struct{}{}
	}
	for _, want := range expectedTriggers {
		_, ok := seen[want]
		assert.True(t, ok, "missing trigger %q", want)
	}

	// --- idempotency partial index ---
	var idempotencyIndex string
	err = s.QueryRowContext(ctx, `
		SELECT indexname FROM pg_indexes
		 WHERE schemaname = current_schema()
		   AND indexname = 'idx_events_idempotency'`).Scan(&idempotencyIndex)
	require.NoError(t, err)
	assert.Equal(t, "idx_events_idempotency", idempotencyIndex)

	// --- FTS GIN index over issues_search.tsv ---
	var ftsGinIndex string
	err = s.QueryRowContext(ctx, `
		SELECT indexname FROM pg_indexes
		 WHERE schemaname = current_schema()
		   AND tablename = 'issues_search'
		   AND indexname = 'idx_issues_search_tsv'`).Scan(&ftsGinIndex)
	require.NoError(t, err)
	assert.Equal(t, "idx_issues_search_tsv", ftsGinIndex)
	var commentGinIndex string
	err = s.QueryRowContext(ctx, `
		SELECT indexdef FROM pg_indexes
		 WHERE schemaname = current_schema()
		   AND tablename = 'comments'
		   AND indexname = 'idx_comments_search'`).Scan(&commentGinIndex)
	require.NoError(t, err)
	assert.Contains(t, commentGinIndex, "USING gin (tsv)")

	// --- text search config ---
	var textSearchConfig string
	err = s.QueryRowContext(ctx, `
		SELECT cfgname FROM pg_ts_config
		 WHERE cfgname = 'kata_simple_unaccent'`).Scan(&textSearchConfig)
	require.NoError(t, err)
	assert.Equal(t, "kata_simple_unaccent", textSearchConfig)

	// --- per-table FK counts ---
	for table, want := range expectedFKCounts {
		var n int
		err := s.QueryRowContext(ctx, `
			SELECT COUNT(*)
			  FROM information_schema.table_constraints
			 WHERE table_schema = current_schema()
			   AND table_name = $1
			   AND constraint_type = 'FOREIGN KEY'`, table).Scan(&n)
		require.NoError(t, err, "fk count query for %s", table)
		assert.Equal(t, want, n, "fk count mismatch on %s", table)
	}

	// --- PL/pgSQL trigger functions exist ---
	for _, fn := range []string{
		"enforce_links_uid_consistency",
		"enforce_uid_immutable",
		"rebuild_issue_search",
		"issues_search_trigger_on_issue",
	} {
		var name string
		err := s.QueryRowContext(ctx, `
			SELECT proname FROM pg_proc p
			  JOIN pg_namespace n ON n.oid = p.pronamespace
			 WHERE n.nspname = current_schema()
			   AND p.proname = $1`, fn).Scan(&name)
		require.NoError(t, err, "missing function %s", fn)
		assert.Equal(t, fn, name)
	}
}

// queryStrings runs a single-column SELECT and returns the values. Fails the
// test on error.
func queryStrings(t *testing.T, s *pgstore.Store, q string) []string {
	t.Helper()
	rows, err := s.QueryContext(t.Context(), q)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var v string
		require.NoError(t, rows.Scan(&v))
		out = append(out, v)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestPostgresRejectsNonUTF8Database(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)

	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })

	dbName := fmt.Sprintf("ascii_test_%d_%d", os.Getpid(), time.Now().UnixNano())
	_, err = admin.ExecContext(ctx, fmt.Sprintf(`CREATE DATABASE %s ENCODING 'SQL_ASCII' LC_COLLATE 'C' LC_CTYPE 'C' TEMPLATE template0`, dbName)) // #nosec G201 -- identifier contains only ascii_test_ and digits.
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.WithoutCancel(t.Context()), fmt.Sprintf(`DROP DATABASE IF EXISTS %s WITH (FORCE)`, dbName)) // #nosec G201 -- identifier contains only ascii_test_ and digits.
	})

	u, err := url.Parse(dsn)
	require.NoError(t, err)
	u.Path = "/" + dbName
	asciiDSN := u.String()

	_, err = pgstore.OpenWithConfig(ctx, asciiDSN, pgstore.Config{
		Schema:     "kata_ascii",
		SchemaMode: pgstore.SchemaModeBootstrap,
	})
	require.ErrorContains(t, err, "Kata needs a UTF8 database")

	asciiDB, err := sql.Open("pgx", asciiDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = asciiDB.Close() })
	var mig74 string
	for _, m := range pgstore.Migrations() {
		if m.ToVersion == 74 {
			mig74 = m.SQL
			break
		}
	}
	require.NotEmpty(t, mig74)
	_, err = asciiDB.ExecContext(ctx, mig74)
	require.ErrorContains(t, err, "Kata needs a UTF8 database")
}
