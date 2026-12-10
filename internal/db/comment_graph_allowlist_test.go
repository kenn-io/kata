package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSQLiteIssueAllowlistBindsOnePlaceholderPerID(t *testing.T) {
	var args []any
	assert.Equal(t, "i.id IN (?,?,?)", SQLiteIssueAllowlist(&args, "i.id", []int64{4, 9, 12}))
	assert.Equal(t, []any{int64(4), int64(9), int64(12)}, args)
}
