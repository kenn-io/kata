package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testenv"
)

func TestLinkedIssueStatements(t *testing.T) {
	// Not parallel: the test swaps a package-wide statement counting hook.
	t.Cleanup(sqlitestore.CountStatementsForTest())
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	testenv.CheckLinkedIssueStatements(t, store)
}

func TestShowIssueLinkStatements(t *testing.T) {
	// Not parallel: the test swaps a package-wide statement counting hook.
	t.Cleanup(sqlitestore.CountStatementsForTest())
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	testenv.CheckShowIssueLinkStatements(t, store)
}
