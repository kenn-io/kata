package sqlitestore_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

func TestPublicationRetainsFederationBaseline(t *testing.T) {
	s := openTestDB(t)
	p := dbtest.PublicationFixture(t, s.InstanceUID())
	result, err := s.PublishFederationProject(t.Context(), p, "publisher")
	require.NoError(t, err)
	_, err = s.RewriteAuthorIdentity(t.Context(), db.RewriteAuthorIdentityParams{ProjectID: result.Project.ID, Actor: "publisher", From: "author", To: "replacement"})
	var federated *db.ProjectFederatedError
	require.ErrorAs(t, err, &federated)
	before, err := s.MaxEventID(t.Context())
	require.NoError(t, err)
	binding, err := s.EnableProjectFederation(t.Context(), result.Project.ID, "publisher")
	require.NoError(t, err)
	require.True(t, binding.Enabled)
	after, err := s.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
	retry, err := s.PublishFederationProject(t.Context(), p, "publisher")
	require.NoError(t, err)
	require.True(t, retry.Replayed)
	require.Equal(t, result.Project.ID, retry.Project.ID)
}
