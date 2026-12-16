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
	require.NotNil(t, issuesync.PublicationValidationError(err, "github"))
}
