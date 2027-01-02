package pgstore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func TestLinkedIssueStatements(t *testing.T) {
	// Not parallel: the test swaps a package-wide statement counting hook.
	t.Cleanup(pgstore.CountStatementsForTest())
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	testenv.CheckLinkedIssueStatements(t, store)
}

func TestShowIssueLinkStatements(t *testing.T) {
	// Not parallel: the test swaps a package-wide statement counting hook.
	t.Cleanup(pgstore.CountStatementsForTest())
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	testenv.CheckShowIssueLinkStatements(t, store)
}
