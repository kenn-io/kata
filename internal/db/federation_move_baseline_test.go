package db

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIndexFederatedMoveEvents(t *testing.T) {
	events := []FoldEvent{
		{UID: "latest-b", IssueUID: "a", Type: "issue.moved", HLCPhysicalMS: 10, HLCCounter: 1, OriginInstanceUID: "b"},
		{UID: "later-edit", IssueUID: "a", Type: "issue.updated", HLCPhysicalMS: 20},
		{UID: "older", IssueUID: "a", Type: "issue.moved", HLCPhysicalMS: 9},
		{UID: "latest-a", IssueUID: "a", Type: "issue.moved", HLCPhysicalMS: 10, HLCCounter: 1, OriginInstanceUID: "a"},
		{UID: "second-issue", IssueUID: "b", Type: "issue.moved", HLCPhysicalMS: 2},
		{UID: "newer-baseline", IssueUID: "b", Type: "issue.snapshot", HLCPhysicalMS: 3},
	}
	index := IndexFederatedMoveEvents(events)
	require.Len(t, index.Winners, 2)
	require.Equal(t, "latest-b", index.Winners["a"].UID)
	require.Equal(t, "newer-baseline", index.Winners["b"].UID)
	require.Len(t, index.Moves, 2)
	require.Equal(t, "latest-b", index.Moves["a"].UID)
	require.Equal(t, "second-issue", index.Moves["b"].UID, "a newer baseline does not retire the retained move")
}
