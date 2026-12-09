package daemon

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

func TestAdoptionSourceErrorExplainsAuthorRewriteIneligibility(t *testing.T) {
	err := adoptionSourceError(fmt.Errorf("%w: project.author_rewritten history cannot be relayed", db.ErrFederationPublicationInvalid))

	var apiErr *api.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Contains(t, apiErr.Hint, "project.author_rewritten")
}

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
