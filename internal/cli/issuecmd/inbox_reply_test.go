package issuecmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestInboxCommentAndBroadcastPresentation(t *testing.T) {
	old := cli.Flags
	t.Cleanup(func() { cli.Flags = old })
	cli.Flags = cli.GlobalFlags{}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	requests := []inboxRequest{{Ref: "abcd", Title: "Finding", From: "worker", Teammate: "review", Message: "inspect evidence", Re: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Kind: "refute"}, {Ref: "efgh", Title: "Coordination", From: "lead", Message: "check finding", Broadcast: true}}
	require.NoError(t, printInbox(cmd, "reader", requests, false))
	require.Contains(t, out.String(), "latest: refute c:9g5fav by worker/review")
	require.Contains(t, out.String(), "broadcast from lead")
}

// Joiners stay in the message but never in the names printed around it.
func TestInboxKeepsJoinersOutOfNames(t *testing.T) {
	const name, message = "عل\u200cی", "می\u200cشود"
	const re = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	requests := []inboxRequest{
		{Ref: "abcd", Title: "t", From: name, Teammate: name, Message: message},
		{Ref: "abcd", Title: "t", From: name, Message: message, Broadcast: true},
		{Ref: "abcd", Title: "t", From: name, Message: message, Re: re, Kind: "refute"},
		{Ref: "abcd", Title: "t", From: name, Message: "latest: refute c:9g5fav by " + name + ": " + message, Re: re, Kind: "refute"},
	}
	for _, mode := range []cli.OutputMode{cli.OutputHuman, cli.OutputAgent} {
		clitest.ResetFlags(t)
		cli.Flags.Mode = mode
		for _, request := range requests {
			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&out)
			require.NoError(t, printInbox(cmd, "reader", []inboxRequest{request}, false))
			require.Contains(t, out.String(), message)
			require.Contains(t, out.String(), "علی")
			require.NotContains(t, out.String(), name)
		}
	}
}

// A project handle can exceed six characters after a collision. The inbox
// must preserve the writing daemon's selected handle.
func TestInboxKeepsExtendedStoredHandle(t *testing.T) {
	request := inboxRequest{From: "worker", Re: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Kind: "refute", Message: "latest: refute c:69g5fav by worker"}
	require.Equal(t, request.Message, inboxAttentionText(request))
}

func TestInboxExplicitPointerUsesProjectWideUID(t *testing.T) {
	request := inboxRequest{From: "worker", Re: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Message: "Inspect finding"}
	// c:<suffix> is issue-relative; --re can point to another issue.
	require.Equal(t, "re "+request.Re+": Inspect finding", inboxAttentionText(request))
}

func TestInboxBroadcastSenderAppearsOnce(t *testing.T) {
	old := cli.Flags
	t.Cleanup(func() { cli.Flags = old })
	cli.Flags = cli.GlobalFlags{}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	require.NoError(t, printInbox(cmd, "reader", []inboxRequest{{Ref: "abcd", Title: "Coordination", From: "lead", Message: "Inspect finding", Broadcast: true}}, false))
	require.Contains(t, out.String(), "broadcast from lead: Inspect finding")
	require.Equal(t, 1, strings.Count(out.String(), "lead"))
}
