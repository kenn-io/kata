package githubsync

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

func TestLinkRejectsInvalidRemoteID(t *testing.T) {
	session := &githubPublishSession{}
	_, err := session.ReadCreated(t.Context(), db.IssuePublicationRemote{ExternalID: "bad/id?#"})
	require.Error(t, err)
	validation := issuesync.PublicationValidationError(err, "github")
	require.NotNil(t, validation)
	_, hint, ok := validation.ValidationDetails()
	require.True(t, ok)
	require.Equal(t, "Use the issue number from the bound repository, then retry.", hint)
}
