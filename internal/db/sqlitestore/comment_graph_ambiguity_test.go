package sqlitestore

import (
	"testing"

	"go.kenn.io/kata/internal/db/dbtest"
)

func TestSelectedCommentGraphAmbiguity(t *testing.T) {
	store, _, _ := incrementalTestStore(t)
	dbtest.CheckSelectedCommentGraphAmbiguity(t, store, store.ExecContext, func(int) string { return "?" })
}
