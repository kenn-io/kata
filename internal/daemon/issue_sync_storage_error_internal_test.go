package daemon

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

func TestIssueSyncBindingChangedRetryGuidance(t *testing.T) {
	err := issueSyncStorageError(fmt.Errorf("validation: %w", db.ErrIssueSyncBindingChanged), "github")
	var apiErr *api.APIError
	require.True(t, errors.As(err, &apiErr))
	require.Equal(t, http.StatusConflict, apiErr.Status)
	require.Equal(t, "issue_sync_binding_changed", apiErr.Code)
	require.Equal(t, "issue sync binding changed during validation; retry", apiErr.Message)
}
