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
}
