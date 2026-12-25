// Package stores opens the stores that the checks in dbtest run against. Each
// area of checks has its own package and runs on both stores from here.
package stores

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testfix"
)

// RunSQLite runs the scenarios against SQLite.
func RunSQLite(t *testing.T, scenarios []dbtest.Scenario) {
	t.Helper()
	dbtest.RunScenarios(t, dbtest.Backend{
		Name: "sqlite",
		Open: func(t *testing.T) db.Storage {
			t.Helper()
			store, err := testfix.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
			require.NoError(t, err)
			t.Cleanup(func() {
				// Check before removing the directory: Unix allows unlinking open databases.
				require.Zero(t, store.Stats().OpenConnections, "scenario must close its database")
			})
			return store
		},
		OpenWithRelayCheckpointCapacity: func(t *testing.T, capacity int64) db.Storage {
			t.Helper()
			store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"), db.WithRelayCheckpointCapacity(capacity))
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			return store
		},
		OpenSame: func(t *testing.T, existing db.Storage) db.Storage {
			t.Helper()
			other, err := sqlitestore.Open(t.Context(), existing.(*sqlitestore.Store).Path())
			require.NoError(t, err)
			t.Cleanup(func() { _ = other.Close() })
			return other
		},
	}, scenarios)
}

// schema is not the default name, so that a query with a fixed schema name fails.
const schema = "conformance"

var template = pgstoretest.NewTemplate(schema)

// RunPostgres runs the scenarios against PostgreSQL. With -short it skips the test.
func RunPostgres(t *testing.T, scenarios []dbtest.Scenario) {
	t.Helper()
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	config := pgstore.DefaultConfig()
	config.Schema = schema
	var dsns sync.Map
	open := func(t *testing.T, dsn string, opts ...db.OpenOption) *pgstore.Store {
		t.Helper()
		store, err := pgstore.OpenWithConfig(t.Context(), dsn, config, opts...)
		require.NoError(t, err)
		return store
	}
	dbtest.RunScenarios(t, dbtest.Backend{
		Name:     "postgres",
		Parallel: 4,
		Open: func(t *testing.T) db.Storage {
			t.Helper()
			dsn, cleanup := template.NewDatabase(t, t.Context())
			t.Cleanup(cleanup)
			store := open(t, dsn)
			dsns.Store(store, dsn)
			return store
		},
		OpenWithRelayCheckpointCapacity: func(t *testing.T, capacity int64) db.Storage {
			t.Helper()
			dsn, cleanup := template.NewDatabase(t, t.Context())
			t.Cleanup(cleanup)
			store := open(t, dsn, db.WithRelayCheckpointCapacity(capacity))
			t.Cleanup(func() { _ = store.Close() })
			return store
		},
		OpenSame: func(t *testing.T, existing db.Storage) db.Storage {
			t.Helper()
			dsn, ok := dsns.Load(existing)
			require.True(t, ok, "OpenSame needs a store from Open")
			other := open(t, dsn.(string))
			t.Cleanup(func() { _ = other.Close() })
			return other
		},
	}, scenarios)
}
