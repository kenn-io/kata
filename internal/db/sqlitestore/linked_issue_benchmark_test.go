package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testenv"
)

func BenchmarkLinkedIssues(b *testing.B) {
	b.Cleanup(sqlitestore.CountStatementsForTest())
	store, err := sqlitestore.Open(b.Context(), filepath.Join(b.TempDir(), "kata.db"))
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, store.Close()) })
	// Kata never collects statistics on SQLite, so the benchmark does not either.
	testenv.BenchmarkLinkedIssues(b, store, func() {})
}
