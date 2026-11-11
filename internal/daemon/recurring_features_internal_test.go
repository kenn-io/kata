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

func TestRecurringHintPreservesOtherFederationErrors(t *testing.T) {
	for _, original := range []error{db.ErrFederatedReadOnly, errors.Join(db.ErrFederatedReadOnly, db.ErrFederatedSpokeUnsupported)} {
		t.Run(original.Error(), func(t *testing.T) {
			err := fmt.Errorf("write: %w", original)
			var response *api.APIError
			require.ErrorAs(t, federationReadOnlyError(err), &response)
			require.Equal(t, http.StatusConflict, response.Status)
			require.Equal(t, "federated_read_only", response.Code)
			require.Equal(t, err.Error(), response.Message)
			require.Empty(t, response.Hint)
		})
	}
}

func TestRecurringSpokeHubHintSurvivesWrapping(t *testing.T) {
	original := errors.Join(db.ErrFederatedReadOnly, db.ErrFederatedSpokeUnsupported, db.ErrRecurringHubRequired)
	err := fmt.Errorf("write: %w", original)
	var response *api.APIError
	require.ErrorAs(t, federationReadOnlyError(err), &response)
	require.Equal(t, http.StatusConflict, response.Status)
	require.Equal(t, "federated_read_only", response.Code)
	require.Equal(t, db.ErrRecurringHubRequired.Error(), response.Message)
	require.Equal(t, "Run the same command against the project's owning hub, for example with --daemon <hub-name>.", response.Hint)
}

// A peer without cron support needs an actionable upgrade hint.
func TestRecurringFederationFeatureRecoveryHint(t *testing.T) {
	err := federationFeatureError(db.RequireEventFeatures("", "cron_v1"))
	var response *api.APIError
	require.ErrorAs(t, err, &response)
	require.Equal(t, http.StatusConflict, response.Status)
	require.Equal(t, "unsupported_event_features", response.Code)
	require.Contains(t, response.Message, "cron_v1")
	require.Contains(t, response.Hint, "required event features")
}

func TestReplicaUnsupportedEventFeaturesMapping(t *testing.T) {
	original := fmt.Errorf("preflight: %w", db.RequireEventFeatures("", db.CronRunSessionsEventFeature))
	var response *api.APIError
	require.ErrorAs(t, federationReplicaAPIError(original), &response)
	require.Equal(t, http.StatusConflict, response.Status)
	require.Equal(t, "unsupported_event_features", response.Code)
	require.Contains(t, response.Message, db.CronRunSessionsEventFeature)
	require.Contains(t, response.Hint, "required event features")
}

func TestReplicaBindingConflictMapping(t *testing.T) {
	original := federationReplicaError(ErrFederationReplicaBindingConflict, "adoption baseline contains session evidence and cannot be adopted through a relay", "adopt the project through a compatible direct hub")
	var response *api.APIError
	require.ErrorAs(t, federationReplicaAPIError(original), &response)
	require.Equal(t, http.StatusConflict, response.Status)
	require.Equal(t, "federation_binding_conflict", response.Code)
	require.Equal(t, original.Error(), response.Message)
	require.Contains(t, response.Hint, "compatible direct hub")
}

func TestFederationAdoptionWorkflowRecoveryHints(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		hint string
	}{
		{"held legacy evidence", db.ErrHeldWorkflowEvidence, "Take an owner backup and consult the held legacy workflows recovery procedure; retained history may continue to block relay."},
		{"argv history", db.ErrUnsupportedEventFeatures, "Projects with argv workflow history cannot be adopted yet; join an empty project and recreate the workflows."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var response *api.APIError
			require.ErrorAs(t, federationReplicaAPIError(fmt.Errorf("adoption: %w", tc.err)), &response)
			require.Equal(t, http.StatusConflict, response.Status)
			require.Equal(t, "unsupported_event_features", response.Code)
			require.Equal(t, tc.hint, response.Hint)
		})
	}
}
