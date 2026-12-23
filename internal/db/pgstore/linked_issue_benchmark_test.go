package pgstore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func BenchmarkLinkedIssues(b *testing.B) {
	b.Cleanup(pgstore.CountStatementsForTest())
	dsn, cleanup := conformanceTemplate.NewDatabase(b, b.Context())
	b.Cleanup(cleanup)
	store, err := pgstore.OpenWithConfig(b.Context(), dsn, conformanceConfig())
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, store.Close()) })
	testenv.BenchmarkLinkedIssues(b, store, func() {
		// Autovacuum would do this on a database in use.
		_, err := store.ExecContext(b.Context(), `ANALYZE`)
		require.NoError(b, err)
	})
}
