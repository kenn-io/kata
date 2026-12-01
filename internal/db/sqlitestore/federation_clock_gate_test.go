package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestFederationClockRecoverySchema58(t *testing.T) {
	for _, prior := range []bool{false, true} {
		name := "fresh"
		if prior {
			name = "upgrade"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "kata.db")
			store, err := sqlitestore.Open(ctx, path)
			require.NoError(t, err)
			project, err := store.CreateProject(ctx, "example-project")
			require.NoError(t, err)
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "retained", Author: "worker"})
			require.NoError(t, err)
			if prior {
				_, err = store.ExecContext(ctx, `UPDATE meta SET value='57' WHERE key='schema_version'`)
				require.NoError(t, err)
				require.NoError(t, store.Close())
				require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
				store, err = sqlitestore.Open(ctx, path)
				require.NoError(t, err)
			}
			t.Cleanup(func() { _ = store.Close() })
			version, err := store.SchemaVersion(ctx)
			require.NoError(t, err)
			require.Equal(t, 58, version)
			retained, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "retained", retained.Title)
		})
	}
}
