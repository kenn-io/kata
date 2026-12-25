package db_test

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

func TestDirectLinkPeersRequiresOrdinaryAuthorityForIncomingSnapshotParent(t *testing.T) {
	t.Parallel()
	event := db.FoldEvent{
		Type:     "issue.snapshot",
		IssueUID: "subject",
		Payload: jsontext.Value(`{"links":[
			{"type":"parent","to_issue_uid":"parent"},
			{"type":"parent","to_issue_uid":"child","incoming":true},
			{"type":"blocks","to_issue_uid":"child"},
			{"type":"blocks","to_issue_uid":"blocker","incoming":true},
			{"type":"related","to_issue_uid":"peer"}
		]}`),
	}
	peers, err := feddb.DirectLinkPeers(event)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"parent": true, "blocker": true, "peer": true}, peers)
}
