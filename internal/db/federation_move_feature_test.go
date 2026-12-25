package db_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// Move payloads carry a projection snapshot that older peers cannot apply.
// The existing feature negotiation must reject them before delivering data.
func TestFederationMoveRequiresFeature(t *testing.T) {
	require.Equal(t, "issue_move_v1", feddb.EventRequiredFeatures("issue.moved"))
	require.ErrorIs(t, feddb.RequireEventFeatures(db.CronEventFeature, feddb.EventRequiredFeatures("issue.moved")), db.ErrUnsupportedEventFeatures)
}
