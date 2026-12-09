package sqlitestore

import (
	"testing"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

func TestSelectedCommentPayloadSize(t *testing.T) {
	store, _, _ := incrementalTestStore(t)
	dbtest.CheckSelectedCommentPayloadSize(t, store, store.QueryContext, store.ExecContext, func(int) string { return "?" }, db.SQLiteCommentUIDExpr)
}
