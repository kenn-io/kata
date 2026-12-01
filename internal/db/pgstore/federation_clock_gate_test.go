package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func TestFederationClockRecoverySchema58(t *testing.T) {
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	for _, tc := range []struct {
		name, schema string
		prior        bool
	}{
		{"fresh", "clock_gate_fresh", false},
		{"upgrade", "clock_gate_upgrade", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := pgstore.OpenWithConfig(t.Context(), dsn, pgstore.Config{Schema: tc.schema, SchemaMode: pgstore.SchemaModeBootstrap})
			require.NoError(t, err)
			project, err := store.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "retained", Author: "worker"})
			require.NoError(t, err)
			if tc.prior {
				require.NoError(t, store.Close())
				admin, err := sql.Open("pgx", dsn)
				require.NoError(t, err)
				t.Cleanup(func() { _ = admin.Close() })
				_, err = admin.ExecContext(t.Context(), `UPDATE clock_gate_upgrade.meta SET value='57' WHERE key='schema_version'`)
				require.NoError(t, err)
				store, err = pgstore.OpenWithConfig(t.Context(), dsn, pgstore.Config{Schema: tc.schema, SchemaMode: pgstore.SchemaModeBootstrap})
				require.NoError(t, err)
			}
			t.Cleanup(func() { _ = store.Close() })
			version, err := store.SchemaVersion(t.Context())
			require.NoError(t, err)
			require.Equal(t, 58, version)
			retained, err := store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "retained", retained.Title)
		})
	}
}
