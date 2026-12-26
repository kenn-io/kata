package crondb

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate/selection"
)

func TestStampEventTeammateSkipsCronOwnedMetadata(t *testing.T) {
	ctx := recurringWriteContext(selection.WithRequest(t.Context(), "worker-1"))
	got, err := db.StampEventTeammate(ctx, "issue.metadata_updated", `{"diff":{}}`)
	require.NoError(t, err)
	require.Equal(t, `{"diff":{}}`, got)
}
