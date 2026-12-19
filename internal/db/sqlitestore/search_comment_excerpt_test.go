package sqlitestore

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCommentExcerptNoLongerMatches(t *testing.T) {
	_, err := commentExcerpt(t.Context(), `"zephyr"`, "edited comment")
	require.ErrorIs(t, err, sql.ErrNoRows)
}
