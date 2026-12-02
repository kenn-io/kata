package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func TestRecurrenceDefaultTimezoneMigration(t *testing.T) {
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "recurrence_default_upgrade"
	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	rec, _, err := store.CreateRecurrence(ctx, db.CreateRecurrenceIn{ProjectID: project.ID, Actor: "tester", Rule: "FREQ=DAILY", DTStart: "2026-05-15", Timezone: "UTC", Template: db.RecurrenceTemplate{Title: "Review"}})
	require.NoError(t, err)
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	_, err = admin.ExecContext(ctx, `ALTER TABLE recurrence_default_upgrade.recurrences DROP COLUMN fallback_timezone; UPDATE recurrence_default_upgrade.meta SET value='56' WHERE key='schema_version'`)
	require.NoError(t, err)
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	got, err := upgraded.GetRecurrenceByID(ctx, rec.ID)
	require.NoError(t, err)
	require.Nil(t, got.FallbackTimezone)
	require.Equal(t, "UTC", got.Timezone)
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	fallback := "UTC"
	inherited, _, err := upgraded.CreateRecurrence(ctx, db.CreateRecurrenceIn{ProjectID: project.ID, Actor: "tester", Rule: "FREQ=DAILY;UNTIL=20260518T030000Z", DTStart: "2026-05-18", Timezone: "UTC", FallbackTimezone: &fallback, Template: db.RecurrenceTemplate{Title: "Inherited"}})
	require.NoError(t, err)
	require.NoError(t, upgraded.RecomputeInheritedRecurrences(ctx, "America/New_York"))
	inherited, err = upgraded.GetRecurrenceByID(ctx, inherited.ID)
	require.NoError(t, err)
	require.Nil(t, inherited.NextOccurrenceKey)
	require.Equal(t, "UTC", *inherited.FallbackTimezone)
	require.NoError(t, upgraded.RecomputeInheritedRecurrences(ctx, ""))
	inherited, err = upgraded.GetRecurrenceByID(ctx, inherited.ID)
	require.NoError(t, err)
	require.Equal(t, "2026-05-18", *inherited.NextOccurrenceKey)
}
