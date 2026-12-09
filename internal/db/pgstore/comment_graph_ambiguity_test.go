package pgstore_test

import (
	"fmt"
	"testing"

	"go.kenn.io/kata/internal/db/dbtest"
)

func TestSelectedCommentGraphAmbiguity(t *testing.T) {
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { _ = store.Close() })
	dbtest.CheckSelectedCommentGraphAmbiguity(t, store, store.ExecContext, func(i int) string { return fmt.Sprintf("$%d", i) })
}
