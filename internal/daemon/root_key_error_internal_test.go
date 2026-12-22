package daemon

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

func TestRootKeyRepinQuotesProject(t *testing.T) {
	err := rootSigningKeyAPIError(&db.RootSigningKeyError{Project: "review notes"})
	var got *api.APIError
	require.ErrorAs(t, err, &got)
	const command = "kata federation root-key repin --project 'review notes'"
	require.Contains(t, got.Message, command)
	require.Equal(t, command, got.Hint)
}
