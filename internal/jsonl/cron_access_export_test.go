package jsonl_test

import (
	"bytes"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/jsonl"
)

func seedSchema49AccessDB(t *testing.T, version string) string {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "legacy-access.db")
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, mcpEventsSQLiteSchema49+`
INSERT OR REPLACE INTO meta(key,value) VALUES
  ('schema_version','`+version+`'),
  ('instance_uid','01ARZ3NDEKTSV4RRFFQ69G5F01'),
  ('project_access_revision','4');
INSERT INTO projects(uid,name) VALUES('01ARZ3NDEKTSV4RRFFQ69G5F02','restricted-project');
INSERT INTO teams(uid,name,revision) VALUES('01ARZ3NDEKTSV4RRFFQ69G5F03','ops',2);
INSERT INTO team_memberships(team_uid,actor) VALUES('01ARZ3NDEKTSV4RRFFQ69G5F03','alice');
INSERT INTO project_access_policies(project_uid,visibility,revision) VALUES('01ARZ3NDEKTSV4RRFFQ69G5F02','teams',3);
INSERT INTO project_access_teams(project_uid,team_uid) VALUES('01ARZ3NDEKTSV4RRFFQ69G5F02','01ARZ3NDEKTSV4RRFFQ69G5F03');`)
	require.NoError(t, err)
	var cronTables int
	require.NoError(t, raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name IN ('cron_access_policies','cron_access_teams')`).Scan(&cronTables))
	require.Zero(t, cronTables, "fixture predates schema 61 cron access tables")
	require.NoError(t, raw.Close())
	return path
}

func assertPreservedProjectAccess(t *testing.T, store *sqlitestore.Store) {
	t.Helper()
	ctx := t.Context()
	team, err := store.TeamByUID(ctx, "01ARZ3NDEKTSV4RRFFQ69G5F03")
	require.NoError(t, err)
	require.Equal(t, "ops", team.Name)
	require.Equal(t, int64(2), team.Revision)
	members, err := store.TeamMembers(ctx, team.UID)
	require.NoError(t, err)
	require.Equal(t, []string{"alice"}, members)
	policy, err := store.ProjectAccessPolicy(ctx, "01ARZ3NDEKTSV4RRFFQ69G5F02")
	require.NoError(t, err)
	require.Equal(t, "teams", policy.Visibility)
	require.Equal(t, int64(3), policy.Revision)
	require.Equal(t, []string{team.UID}, policy.TeamUIDs)
	cronPolicy, err := store.CronAccessPolicy(ctx, "01ARZ3NDEKTSV4RRFFQ69G5F02")
	require.NoError(t, err)
	require.Equal(t, "any", cronPolicy.Define.Mode)
	require.Equal(t, "any", cronPolicy.Observe.Mode)
}

func TestCronAccessExportRespectsSchemaVersion(t *testing.T) {
	t.Run("read-only export of schema 49 preserves project access", func(t *testing.T) {
		ctx := t.Context()
		path := seedSchema49AccessDB(t, "49")
		ro, err := sqlitestore.Open(ctx, path, db.ReadOnly())
		require.NoError(t, err)
		t.Cleanup(func() { _ = ro.Close() })

		var buf bytes.Buffer
		require.NoError(t, jsonl.Export(ctx, ro, &buf, jsonl.ExportOptions{}))

		restored, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "restored.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = restored.Close() })
		require.NoError(t, jsonl.Import(ctx, bytes.NewReader(buf.Bytes()), restored))
		assertPreservedProjectAccess(t, restored)
	})

	t.Run("auto-cutover from schema 40 preserves project access", func(t *testing.T) {
		t.Setenv("KATA_HOME", t.TempDir())
		ctx := t.Context()
		path := seedSchema49AccessDB(t, "40")

		require.NoError(t, jsonl.AutoCutover(ctx, path))
		upgraded, err := sqlitestore.Open(ctx, path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = upgraded.Close() })
		version, err := upgraded.SchemaVersion(ctx)
		require.NoError(t, err)
		require.Equal(t, db.CurrentSchemaVersion(), version)
		assertPreservedProjectAccess(t, upgraded)
	})

	t.Run("read-only export of schema 60 preserves project access", func(t *testing.T) {
		ctx := t.Context()
		path := filepath.Join(t.TempDir(), "schema-60.db")
		store, err := sqlitestore.Open(ctx, path)
		require.NoError(t, err)
		project, err := store.CreateProject(ctx, "restricted-project")
		require.NoError(t, err)
		team, _, err := store.CreateTeam(ctx, "ops", "owner")
		require.NoError(t, err)
		_, err = store.SetTeamMembership(ctx, team.UID, "alice", true, "owner")
		require.NoError(t, err)
		_, _, err = store.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{
			ProjectUID: project.UID,
			Visibility: "teams",
			TeamUIDs:   []string{team.UID},
			Revision:   1,
		}, "owner")
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `DROP TABLE cron_access_teams; DROP TABLE cron_access_policies; ALTER TABLE import_mappings DROP COLUMN status_only; UPDATE meta SET value='60' WHERE key='schema_version';`)
		require.NoError(t, err)
		require.NoError(t, store.Close())

		ro, err := sqlitestore.Open(ctx, path, db.ReadOnly())
		require.NoError(t, err)
		t.Cleanup(func() { _ = ro.Close() })

		var buf bytes.Buffer
		require.NoError(t, jsonl.Export(ctx, ro, &buf, jsonl.ExportOptions{}))

		restored, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "restored-60.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = restored.Close() })
		require.NoError(t, jsonl.Import(ctx, bytes.NewReader(buf.Bytes()), restored))
		got, err := restored.ProjectAccessPolicy(ctx, project.UID)
		require.NoError(t, err)
		require.Equal(t, "teams", got.Visibility)
		require.Equal(t, []string{team.UID}, got.TeamUIDs)
	})

	t.Run("schema 61 missing cron access tables still errors", func(t *testing.T) {
		ctx := t.Context()
		path := filepath.Join(t.TempDir(), "corrupt-61.db")
		store, err := sqlitestore.Open(ctx, path)
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `DROP TABLE cron_access_teams; DROP TABLE cron_access_policies;`)
		require.NoError(t, err)
		require.NoError(t, store.Close())

		ro, err := sqlitestore.Open(ctx, path, db.ReadOnly())
		require.NoError(t, err)
		t.Cleanup(func() { _ = ro.Close() })

		var buf bytes.Buffer
		err = jsonl.Export(ctx, ro, &buf, jsonl.ExportOptions{})
		require.ErrorContains(t, err, "cron_access_policies")
	})
}
