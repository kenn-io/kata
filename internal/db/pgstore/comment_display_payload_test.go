package pgstore_test

import (
	"fmt"
	"testing"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

func TestSelectedCommentPayloadSize(t *testing.T) {
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { _ = store.Close() })
	dbtest.CheckSelectedCommentPayloadSize(t, store, store.QueryContext, store.ExecContext, func(i int) string { return fmt.Sprintf("$%d", i) }, db.PostgresCommentUIDExpr)
}
