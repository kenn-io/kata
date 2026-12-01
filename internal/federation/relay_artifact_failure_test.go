package federation

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRelayArtifactFailureClassification(t *testing.T) {
	other := errors.New("storage unavailable")
	require.Same(t, other, relayArtifactFailure(other))
	for _, code := range []int{http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			original := fmt.Errorf("exchange: %w", &HubStatusError{StatusCode: code})
			result := relayArtifactFailure(original)
			var status *HubStatusError
			if code == http.StatusNotFound {
				require.False(t, errors.As(result, &status))
				require.Contains(t, result.Error(), "relay artifact exchange failed")
				require.Contains(t, result.Error(), original.Error())
			} else {
				require.Same(t, original, result)
				require.ErrorAs(t, result, &status)
				require.Equal(t, code, status.StatusCode)
			}
		})
	}
}
