package client

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestInboxSnapshotChecksumVector(t *testing.T) {
	var sum InboxSnapshotChecksum
	require.Equal(t, "v1:2dba5dbc339e7316aea2683faf839c1b7b1ee2313db792112588118df066aa35", sum.Sum())
	sum.AddPage(&generated.ListInboxResponse{Requests: []generated.InboxRequest{{IssueUID: "issue", ProjectUID: "project", Ref: "abc", QualifiedRef: "p#abc", Title: "Café", From: "Alice", FromAddress: "alice/team", Teammate: new("team"), Message: "hello 🌍", Re: new("uid"), Kind: new("reply"), Broadcast: new(true)}}, Oversized: []string{"p#large"}})
	sum.AddPage(&generated.ListInboxResponse{})
	sum.AddPage(&generated.ListInboxResponse{Oversized: []string{"p#large"}})
	require.Equal(t, "v1:f0fa233a0f36674c1f168b5070cbaf9f137555e98d952e8712f95a3b7795d0f6", sum.Sum())
}
