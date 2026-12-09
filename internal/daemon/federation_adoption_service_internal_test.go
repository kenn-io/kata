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

func TestAdoptionSourceErrorClassification(t *testing.T) {
	operational := adoptionSourceError(errors.New("snapshot unavailable"))
	var failure *api.APIError
	require.ErrorAs(t, operational, &failure)
	require.Equal(t, 500, failure.Status)
	ineligible := adoptionSourceError(fmt.Errorf("%w: source contains unsupported cron records", db.ErrFederationPublicationInvalid))
	require.ErrorAs(t, ineligible, &failure)
	require.Equal(t, 409, failure.Status)
	require.Contains(t, failure.Hint, "cron records")
}

type adoptionTestHubError struct {
	status int
	body   string
}

func (e *adoptionTestHubError) Error() string    { return e.body }
func (e *adoptionTestHubError) HTTPStatus() int  { return e.status }
func (e *adoptionTestHubError) HTTPBody() string { return e.body }

// A failed first sync must not read like progress that a plain retry finishes.
func TestAdoptionSyncFailureGuidanceDistinguishesCause(t *testing.T) {
	for _, tc := range []struct {
		name    string
		syncErr error
		want    []string
		reject  string
	}{
		{"unfinished_turn", nil, []string{"Source writes remain paused", "still in progress"}, "failed"},
		{"signing_rejected", &adoptionTestHubError{status: http.StatusUnauthorized, body: `{"status":401,"error":{"code":"signature_invalid","message":"federation signature rejected"}}`},
			[]string{"Source writes remain paused", "request signature", "kata federation signing configure"}, "still in progress"},
		{"hub_refused", &adoptionTestHubError{status: http.StatusForbidden, body: `{"status":403,"error":{"code":"forbidden","message":"private hub detail"}}`},
			[]string{"Source writes remain paused", "403", "forbidden"}, "private hub detail"},
		{"local_failure", errors.New("private local detail"), []string{"Source writes remain paused", "daemon log"}, "private local detail"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warning := adoptionSyncWarning(tc.syncErr, "hub-project-uid")
			for _, want := range tc.want {
				require.Contains(t, warning, want)
			}
			require.NotContains(t, warning, tc.reject)
		})
	}
}
