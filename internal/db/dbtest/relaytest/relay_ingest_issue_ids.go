package relaytest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

// RunRelayIngestReturnsLocalIssueIDs proves the events relay acceptance
// returns for publication name the local issue they materialized, as the
// events legacy federation ingest returns do. Hooks resolve their issue
// block from that ID.
func RunRelayIngestReturnsLocalIssueIDs(t *testing.T, store db.Storage) {
	relayed := dbtest.AcceptRelayedIssueCreation(t, store)
	issue, err := store.IssueByUID(t.Context(), relayed.IssueUID, db.IncludeDeletedYes)
	require.NoError(t, err)
	types := map[string]bool{}
	for _, event := range relayed.Accepted.InsertedEvents {
		if event.IssueUID == nil || *event.IssueUID != relayed.IssueUID {
			continue
		}
		types[event.Type] = true
		require.NotNil(t, event.IssueID, "%s event names its local issue", event.Type)
		require.Equal(t, issue.ID, *event.IssueID, "%s event names its local issue", event.Type)
	}
	require.Equal(t, map[string]bool{"issue.created": true, "issue.commented": true}, types)
}
