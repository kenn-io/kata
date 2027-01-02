package jsonl

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testfix"
	"go.kenn.io/kit/atomicfile"
)

func TestRewriteV7EventPayloadsUsesDeterministicJSON(t *testing.T) {
	lookup := map[issueLookupKey]issueLookupInfo{
		{projectID: 7, number: 1}: {shortID: "one", uid: "uid-one"},
		{projectID: 7, number: 2}: {shortID: "two", uid: "uid-two"},
	}
	want := `{"payload":{"from_short_id":"one","from_uid":"uid-one","to_short_id":"two","to_uid":"uid-two","type":"related","z":1},"project_id":7,"type":"issue.linked","z":1}`

	for range 100 {
		envs := []Envelope{{Kind: KindEvent, Data: jsontext.Value(`{"z":1,"project_id":7,"type":"issue.linked","payload":{"z":1,"from_number":1,"to_number":2,"type":"related"}}`)}}
		require.NoError(t, rewriteV7EventPayloads(envs, lookup))
		require.Equal(t, want, string(envs[0].Data))
	}
}

func TestImportCutoverTargetRejectsMissingExportEvent(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	source, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = source.Close() })
	project, err := source.CreateProject(ctx, "source-project")
	require.NoError(t, err)
	_, _, err = source.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "History to preserve", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, source.Close())

	exportPath := path + ".jsonl"
	expectedEvents, err := exportCutoverSource(ctx, path, exportPath)
	require.NoError(t, err)
	contents, err := os.ReadFile(exportPath) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	records, err := NewDecoder(bytes.NewReader(contents)).ReadAll(ctx)
	require.NoError(t, err)
	var incomplete bytes.Buffer
	encoder := NewEncoder(&incomplete)
	var dropped bool
	for _, record := range records {
		if record.Kind == KindEvent && !dropped {
			dropped = true
			continue
		}
		require.NoError(t, encoder.Write(record))
	}
	require.True(t, dropped)
	require.NoError(t, os.WriteFile(exportPath, incomplete.Bytes(), 0o600))

	err = importCutoverTarget(ctx, exportPath, path+".target", expectedEvents)

	require.ErrorContains(t, err, "event count mismatch")
}

func TestAutoCutoverRefusesSourceChangedAfterExport(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	source, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	project, err := source.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "exported title", Author: "example-actor",
	})
	require.NoError(t, err)
	_, err = source.ExecContext(ctx, `UPDATE meta SET value='28' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, source.Close())
	err = autoCutover(ctx, path, cutoverOperations{replaceFile: atomicfile.Replace, exportSource: func(ctx context.Context, sourcePath, exportPath string) (int64, error) {
		count, err := exportCutoverSource(ctx, sourcePath, exportPath)
		if err != nil {
			return count, err
		}
		writer, err := sql.Open("sqlite", sourcePath)
		require.NoError(t, err)
		_, err = writer.ExecContext(ctx, `UPDATE issues SET title='committed after export' WHERE uid=?`, issue.UID)
		require.NoError(t, err)
		// Closing the last writer checkpoints/removes its WAL. A sidecar-only
		// check cannot detect that the exported snapshot is now stale.
		require.NoError(t, writer.Close())
		return count, nil
	}})
	require.ErrorContains(t, err, "source changed during cutover")
	retained, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, retained.Close()) })
	var title, version string
	require.NoError(t, retained.QueryRowContext(ctx, `SELECT title FROM issues WHERE uid=?`, issue.UID).Scan(&title))
	require.Equal(t, "committed after export", title)
	require.NoError(t, retained.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='schema_version'`).Scan(&version))
	require.Equal(t, "28", version)
	backups, err := filepath.Glob(path + ".bak.*")
	require.NoError(t, err)
	require.Empty(t, backups)
	temps, err := filepath.Glob(path + ".import.tmp.*")
	require.NoError(t, err)
	require.Empty(t, temps)
}

// A failed install leaves the source retryable, or its backup when the restore
// also fails, and keeps the cutover artifacts for inspection.
func TestAutoCutoverInstallFailure(t *testing.T) {
	stage := func(t *testing.T) string {
		t.Helper()
		t.Setenv("KATA_HOME", t.TempDir())
		path := cutoverFilePath(filepath.Join(t.TempDir(), "kata.db"))
		source, err := sqlitestore.Open(t.Context(), path)
		require.NoError(t, err)
		project, err := source.CreateProject(t.Context(), "example-project")
		require.NoError(t, err)
		_, _, err = source.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "backup issue", Author: "example-actor"})
		require.NoError(t, err)
		_, err = source.ExecContext(t.Context(), `UPDATE meta SET value='28' WHERE key='schema_version'`)
		require.NoError(t, err)
		require.NoError(t, source.Close())
		return path
	}
	issueTitle := func(t *testing.T, path string) string {
		t.Helper()
		raw, err := sql.Open("sqlite", path)
		require.NoError(t, err)
		defer func() { require.NoError(t, raw.Close()) }()
		var title string
		require.NoError(t, raw.QueryRowContext(t.Context(), `SELECT title FROM issues WHERE title='backup issue'`).Scan(&title))
		return title
	}
	installErr := errors.New("injected install failure")
	run := func(path string, restore error) (backup string, err error) {
		err = autoCutover(t.Context(), path, cutoverOperations{
			exportSource: exportCutoverSource,
			replaceFile: func(from, to string) error {
				if from == path {
					backup = to
					return atomicfile.Replace(from, to)
				}
				if from == backup && restore != nil {
					return restore
				}
				if from == backup {
					return atomicfile.Replace(from, to)
				}
				return installErr
			},
		})
		return backup, err
	}

	t.Run("restore fails", func(t *testing.T) {
		path := stage(t)
		restoreErr := errors.New("injected restore failure")
		backup, err := run(path, restoreErr)
		require.ErrorIs(t, err, installErr)
		require.ErrorIs(t, err, restoreErr)
		require.NoFileExists(t, path)
		require.NotEmpty(t, backup)
		require.FileExists(t, backup)
		require.Equal(t, "backup issue", issueTitle(t, backup))
		require.FileExists(t, path+".import.tmp.jsonl")
		require.FileExists(t, path+".import.tmp.db")
		require.ErrorIs(t, CheckCutoverSource(t.Context(), path), ErrCutoverInProgress)
	})

	t.Run("restore succeeds and retry upgrades", func(t *testing.T) {
		path := stage(t)
		backup, err := run(path, nil)
		require.ErrorIs(t, err, installErr)
		require.FileExists(t, path)
		require.NotEmpty(t, backup)
		require.NoFileExists(t, backup)
		require.NoFileExists(t, path+".import.tmp.jsonl")
		require.NoFileExists(t, path+".import.tmp.db")
		version, err := sqlitestore.PeekSchemaVersion(t.Context(), path)
		require.NoError(t, err)
		require.Equal(t, 28, version)
		require.Equal(t, "backup issue", issueTitle(t, path))
		require.NoError(t, autoCutover(t.Context(), path, cutoverOperations{exportSource: exportCutoverSource, replaceFile: atomicfile.Replace}))
		version, err = sqlitestore.PeekSchemaVersion(t.Context(), path)
		require.NoError(t, err)
		require.Equal(t, db.CurrentSchemaVersion(), version)
		require.Equal(t, "backup issue", issueTitle(t, path))
	})
}

// Index-only upgrades, and the one that adds the MCP Events table, must
// match the fresh-store catalog without exporting.
func TestAutoCutoverAddsIndexOnlyVersionsInPlace(t *testing.T) {
	for _, version := range []int{41, 42, 43, 44, 45, 46, 47, 48, 49, 50, 52, 71} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			t.Setenv("KATA_HOME", t.TempDir())
			path := indexOnlySource(t, version)
			fresh, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "fresh.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, fresh.Close()) })
			var exported bool
			err = autoCutover(t.Context(), path, cutoverOperations{
				replaceFile: atomicfile.Replace,
				exportSource: func(ctx context.Context, sourcePath, exportPath string) (int64, error) {
					exported = true
					return exportCutoverSource(ctx, sourcePath, exportPath)
				},
			})
			require.NoError(t, err)
			require.False(t, exported)
			upgraded, err := sqlitestore.Open(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, upgraded.Close()) })
			got, err := upgraded.SchemaVersion(t.Context())
			require.NoError(t, err)
			require.Equal(t, db.CurrentSchemaVersion(), got)
			catalog := func(store *sqlitestore.Store) [][4]sql.NullString {
				rows, err := store.QueryContext(t.Context(), `SELECT type,name,tbl_name,sql FROM sqlite_master ORDER BY name`)
				require.NoError(t, err)
				defer func() { require.NoError(t, rows.Close()) }()
				var entries [][4]sql.NullString
				for rows.Next() {
					var entry [4]sql.NullString
					require.NoError(t, rows.Scan(&entry[0], &entry[1], &entry[2], &entry[3]))
					if entry[0].String == "table" && entry[1].String == "pending_claim_requests" {
						entry[3].String = strings.Replace(entry[3].String, ", accepted_upstream INTEGER NOT NULL DEFAULT 0,\n", ",\n  accepted_upstream INTEGER NOT NULL DEFAULT 0,\n", 1)
					}
					if entry[0].String == "table" && entry[1].String == "api_tokens" {
						entry[3].String = strings.Replace(entry[3].String, ", access TEXT NOT NULL DEFAULT 'write',\n", ",\n  access       TEXT NOT NULL DEFAULT 'write',\n", 1)
					}
					if entry[0].String == "table" && entry[1].String == "import_mappings" {
						entry[3].String = strings.Replace(entry[3].String, ", source_snapshot TEXT,\n", ",\n  source_snapshot       TEXT,\n", 1)
					}
					if entry[0].String == "table" && entry[1].String == "federation_bindings" {
						entry[3].String = strings.Replace(entry[3].String, ", replay_generation INTEGER NOT NULL DEFAULT 0,\n", ",\n  replay_generation INTEGER NOT NULL DEFAULT 0,\n", 1)
					}
					entries = append(entries, entry)
				}
				require.NoError(t, rows.Err())
				return entries
			}
			require.Equal(t, catalog(fresh), catalog(upgraded))
			var resolved, issueUID int
			require.NoError(t, upgraded.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE type='index' AND name='idx_events_resolved_issue_uid'`).Scan(&resolved))
			require.NoError(t, upgraded.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE type='index' AND name='idx_events_issue_uid_id'`).Scan(&issueUID))
			require.Zero(t, resolved, "schema 51 drops the payload-derived issue index")
			require.Equal(t, 1, issueUID)
		})
	}
}

func TestAutoCutoverInPlaceFailureLeavesSourceRetryable(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	path := indexOnlySource(t, 41)
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	// Inject a conflicting index to fail the last step after earlier DDL ran.
	_, err = raw.ExecContext(t.Context(), `CREATE INDEX idx_events_moved_from_id ON events(id)`)
	require.NoError(t, err)
	ops := cutoverOperations{exportSource: func(context.Context, string, string) (int64, error) {
		t.Fatal("index-only upgrade exported the source")
		return 0, nil
	}, replaceFile: atomicfile.Replace}
	require.ErrorContains(t, autoCutover(t.Context(), path, ops), "add index idx_events_moved_from_id")
	var version, indexes int
	require.NoError(t, raw.QueryRowContext(t.Context(), `SELECT value FROM meta WHERE key='schema_version'`).Scan(&version))
	require.Equal(t, 41, version)
	require.NoError(t, raw.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE name='idx_issues_project_created'`).Scan(&indexes))
	require.Zero(t, indexes)
	_, err = raw.ExecContext(t.Context(), `DROP INDEX idx_events_moved_from_id`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	require.NoError(t, autoCutover(t.Context(), path, ops))
	version, err = sqlitestore.PeekSchemaVersion(t.Context(), path)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
}

func indexOnlySource(t *testing.T, version int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kata.db")
	source, err := sqlitestore.Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = source.Close() })
	if version < 79 {
		_, err = source.ExecContext(t.Context(), `ALTER TABLE federation_bindings DROP COLUMN replay_generation`)
		require.NoError(t, err)
	}
	if version <= 52 {
		_, err = source.ExecContext(t.Context(), testfix.DropCloseMessageSearchSQL+`ALTER TABLE pending_claim_requests DROP COLUMN accepted_upstream`)
		require.NoError(t, err)
		_, err = source.ExecContext(t.Context(), `ALTER TABLE api_tokens DROP COLUMN access`)
		require.NoError(t, err)
		_, err = source.ExecContext(t.Context(), `ALTER TABLE import_mappings DROP COLUMN source_snapshot`)
		require.NoError(t, err)
	}
	if version < 51 {
		// Schema 51 replaced the released schema 43 index with a header-UID index.
		var raw []byte
		raw, err = os.ReadFile(filepath.Join("testdata", "schema_v49.sql"))
		require.NoError(t, err)
		_, ddl, found := strings.Cut(string(raw), "CREATE INDEX idx_events_resolved_issue_uid ")
		require.True(t, found)
		ddl, _, found = strings.Cut(ddl, ";")
		require.True(t, found)
		_, err = source.ExecContext(t.Context(), "DROP INDEX idx_events_issue_uid_id; CREATE INDEX idx_events_resolved_issue_uid "+ddl)
		require.NoError(t, err)
	}
	for _, step := range []struct {
		to      int
		indexes []string
		tables  []string
	}{
		{42, []string{"idx_issues_project_created", "idx_issues_created"}, nil},
		{43, []string{"idx_events_resolved_issue_uid"}, nil},
		{44, []string{"idx_events_reset_from"}, nil},
		{45, []string{"idx_issues_uid_prefix", "idx_issues_project_uid_prefix"}, nil},
		{46, []string{"idx_issues_project_ready_priority", "idx_issues_ready_priority"}, nil},
		{47, []string{"idx_issues_ready_updated"}, nil},
		{48, []string{"idx_events_moved_from_id"}, nil},
		{49, []string{"idx_events_cron_run_uid"}, nil},
		{50, nil, []string{"mcp_event_subscriptions"}},
		{53, []string{"idx_events_project_moves"}, nil},
		{59, []string{"idx_cron_runs_project_skipped"}, nil},
		{60, []string{"idx_events_cron_summary_v2", "idx_cron_runs_summary_v2"}, nil},
		{61, []string{"idx_cron_access_teams_team"}, []string{"cron_access_teams", "cron_access_policies"}},
		{62, []string{"idx_events_close_idempotency"}, nil},
		{63, []string{"idx_events_claim_violated"}, nil},
		{65, []string{"idx_issue_claims_issue", "idx_pending_claim_requests_issue"}, nil},
		{70, []string{"idx_events_link_history"}, nil},
		{73, []string{"idx_events_next_claim"}, nil},
		{76, []string{"idx_events_issue_status"}, nil},
		{78, []string{"idx_events_project_events"}, []string{"event_link_refs"}},
		{79, []string{"idx_federation_reset_import_mappings_owner"}, []string{"federation_reset_import_mappings"}},
		{80, []string{"idx_events_project_created", "idx_events_project_type_id"}, nil},
	} {
		if step.to > version {
			if step.to == 78 {
				_, err = source.ExecContext(t.Context(), `DROP TRIGGER events_ai_link_refs; DROP TRIGGER events_au_link_refs; DROP TRIGGER events_ad_link_refs`)
				require.NoError(t, err)
			}
			for _, name := range step.indexes {
				_, err = source.ExecContext(t.Context(), `DROP INDEX `+name)
				require.NoError(t, err)
			}
			for _, name := range step.tables {
				_, err = source.ExecContext(t.Context(), `DROP TABLE `+name)
				require.NoError(t, err)
			}
		}
	}
	_, err = source.ExecContext(t.Context(), `UPDATE meta SET value=? WHERE key='schema_version'`, version)
	require.NoError(t, err)
	require.NoError(t, source.Close())
	return path
}

func TestAutoCutoverIndexesHistoricalCloseMessages(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	source, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = source.Close() })
	_, err = source.ExecContext(ctx, testfix.DropCloseMessageSearchSQL+`DROP INDEX idx_events_link_history; DROP INDEX idx_events_next_claim; DROP INDEX idx_events_issue_status; DROP TRIGGER events_ai_link_refs; DROP TRIGGER events_au_link_refs; DROP TRIGGER events_ad_link_refs; DROP INDEX idx_events_project_events; DROP TABLE event_link_refs; DROP INDEX idx_events_project_created; DROP INDEX idx_events_project_type_id`)
	require.NoError(t, err)
	project, err := source.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Upgrade", Author: "tester"})
	require.NoError(t, err)
	_, _, _, err = source.CloseIssue(ctx, issue.ID, "wontfix", "tester", "Retired the old formatter", nil)
	require.NoError(t, err)
	_, err = source.ExecContext(ctx, `DROP TABLE federation_reset_import_mappings; ALTER TABLE federation_bindings DROP COLUMN replay_generation; UPDATE meta SET value='68' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, source.Close())

	require.NoError(t, autoCutover(ctx, path, cutoverOperations{
		exportSource: func(context.Context, string, string) (int64, error) {
			t.Fatal("schema 68 must upgrade without exporting")
			return 0, nil
		},
		replaceFile: atomicfile.Replace,
	}))
	upgraded, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	hits, err := upgraded.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "formatter"})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, issue.UID, hits[0].Issue.UID)
	require.Equal(t, []string{"close_message"}, hits[0].MatchedIn)
	_, err = upgraded.PurgeIssue(ctx, hits[0].Issue.ID, "tester", nil)
	require.NoError(t, err)
	var count int
	require.NoError(t, upgraded.QueryRowContext(ctx, `SELECT count(*) FROM close_messages_fts WHERE close_messages_fts MATCH 'formatter'`).Scan(&count))
	require.Zero(t, count)
}
