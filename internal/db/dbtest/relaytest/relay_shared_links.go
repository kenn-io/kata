package relaytest

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/feddb"
)

// RunRelayEventReleasePeerAccess checks access before offering events.
func RunRelayEventReleasePeerAccess(t *testing.T, store db.Storage, backend dbtest.Backend) {
	ctx := t.Context()
	fixture := dbtest.NewRelaySharedAccessFixture(t, store)
	features := feddb.WithRelayPeerEventFeatures(ctx, feddb.SupportedEventFeatures)
	denied := errors.New("peer denied")
	rejectPeer := db.WithProjectAccessTransactionCheck(features, func(_ context.Context, _ db.Transaction, uid string) error {
		if uid == fixture.Projects[1].UID {
			return denied
		}
		return nil
	})
	_, _, err := store.CreateLinkAndEvent(feddb.WithRootAttribution(ctx, fixture.Signer, "member"), db.CreateLinkParams{FromIssueID: fixture.Issues[0].ID, ToIssueID: fixture.Issues[1].ID, Type: "parent", Author: "member"}, db.LinkEventParams{EventType: "issue.linked", EventIssueID: fixture.Issues[0].ID, Actor: "member", FromUID: fixture.Issues[0].UID, ToUID: fixture.Issues[1].UID})
	require.NoError(t, err)
	binding := fixture.Grant.Enrollment.RelayBindingUID
	before := dbtest.RelayStateForBinding(t, store, binding)
	out, err := store.PendingRelayDeliveries(rejectPeer, binding, db.RelayStreamEvent, 100)
	require.ErrorIs(t, err, denied)
	require.Empty(t, out)
	require.Equal(t, before, dbtest.RelayStateForBinding(t, store, binding))
	checks := 0
	countPeer := db.WithProjectAccessTransactionCheck(features, func(_ context.Context, _ db.Transaction, uid string) error {
		if uid == fixture.Projects[1].UID {
			checks++
		}
		return nil
	})
	offered, err := store.PendingRelayDeliveries(countPeer, binding, db.RelayStreamEvent, 100)
	require.NoError(t, err)
	require.Equal(t, 1, checks)
	require.NotEmpty(t, offered)
	retry, err := store.PendingRelayDeliveries(features, binding, db.RelayStreamEvent, 100)
	require.NoError(t, err)
	require.Equal(t, offered, retry)
	last := offered[len(offered)-1]
	require.NoError(t, store.AckRelayDeliveries(ctx, binding, 1, db.RelayStreamEvent, last.Sequence, last.Digest))
	peerComment, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: fixture.Issues[1].ID, Author: "member", Body: "Peer comment"})
	require.NoError(t, err)
	_, reply, err := store.CreateComment(feddb.WithRootAttribution(ctx, fixture.Signer, "member"), db.CreateCommentParams{IssueID: fixture.Issues[0].ID, Author: "member", Body: "Cross-project reply", ReplyToUID: peerComment.UID, ReplyKind: "reply"})
	require.NoError(t, err)
	rejectOlder := db.WithProjectAccessTransactionCheck(ctx, func(_ context.Context, _ db.Transaction, uid string) error {
		if uid == fixture.Projects[1].UID {
			return denied
		}
		return nil
	})
	_, err = store.PendingRelayDeliveries(rejectOlder, binding, db.RelayStreamEvent, 100)
	require.ErrorIs(t, err, denied)
	_, ordinary, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: fixture.Projects[0].ID, Author: "member", Title: "Before crossing"})
	require.NoError(t, err)
	_, crossing, err := store.CreateLinkAndEvent(feddb.WithRootAttribution(ctx, fixture.Signer, "member"), db.CreateLinkParams{FromIssueID: fixture.Issues[0].ID, ToIssueID: fixture.Issues[1].ID, Type: "related", Author: "member"}, db.LinkEventParams{EventType: "issue.linked", EventIssueID: fixture.Issues[0].ID, Actor: "member", FromUID: fixture.Issues[0].UID, ToUID: fixture.Issues[1].UID})
	require.NoError(t, err)
	checks = 0
	olderPeer := db.WithProjectAccessTransactionCheck(ctx, func(_ context.Context, _ db.Transaction, uid string) error {
		if uid == fixture.Projects[1].UID {
			checks++
		}
		return nil
	})
	prefix, err := store.PendingRelayDeliveries(olderPeer, binding, db.RelayStreamEvent, 100)
	require.NoError(t, err)
	require.Equal(t, 1, checks)
	require.Len(t, prefix, 2)
	require.Equal(t, reply.UID, prefix[0].SourceUID)
	require.Equal(t, ordinary.UID, prefix[1].SourceUID)
	replayed, err := store.PendingRelayDeliveries(ctx, binding, db.RelayStreamEvent, 100)
	require.NoError(t, err)
	require.Equal(t, prefix, replayed)
	require.NoError(t, store.AckRelayDeliveries(ctx, binding, 1, db.RelayStreamEvent, prefix[1].Sequence, prefix[1].Digest))
	_, err = store.PendingRelayDeliveries(ctx, binding, db.RelayStreamEvent, 100)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	next, err := store.PendingRelayDeliveries(features, binding, db.RelayStreamEvent, 100)
	require.NoError(t, err)
	require.Len(t, next, 1)
	require.Equal(t, crossing.UID, next[0].SourceUID)
	require.Equal(t, crossing.ContentHash, next[0].SourceHash)
	require.NoError(t, store.AckRelayDeliveries(ctx, binding, 1, db.RelayStreamEvent, next[0].Sequence, next[0].Digest))
	// The hub has not received the linked peer project.
	hub := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, hub.Close()) })
	upstream, upstreamEpoch := setupRelayHop(t, store, hub, fixture.Projects[0], "unresolved-hub", true)
	syncRelayHop(features, t, store, hub, upstream, upstreamEpoch, db.RelayStreamEvent, db.RelayStreamReceipt)
	hubProject, err := hub.ProjectByUID(ctx, fixture.Projects[0].UID)
	require.NoError(t, err)
	policy, err := hub.ProjectAccessPolicy(ctx, hubProject.UID)
	require.NoError(t, err)
	parent, _, err := hub.CreateAPIToken(ctx, db.CreateAPITokenParams{Actor: "member", AdminActor: "admin", TeamUIDs: policy.TeamUIDs, PlaintextToken: "unresolved-leaf-parent-test-token"})
	require.NoError(t, err)
	grant, err := hub.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: hubProject.ID, ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000008", ProtocolVersion: db.RelayProtocolVersion, Token: "unresolved-leaf-relay-test-token"})
	require.NoError(t, err)
	downstream, epoch := grant.Enrollment.RelayBindingUID, grant.Enrollment.RelayResetEpoch

	// Earlier ordinary events may be offered as a prefix. The link must stop
	// an old peer before the missing endpoint's project reaches this hub.
	for {
		items, err := hub.PendingRelayDeliveries(ctx, downstream, db.RelayStreamEvent, 100)
		if err != nil {
			require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
			break
		}
		require.NotEmpty(t, items)
		last := items[len(items)-1]
		require.NoError(t, hub.AckRelayDeliveries(ctx, downstream, epoch, db.RelayStreamEvent, last.Sequence, last.Digest))
	}
	items, err := hub.PendingRelayDeliveries(features, downstream, db.RelayStreamEvent, 100)
	require.NoError(t, err)
	require.NotEmpty(t, items)
	found := false
	for _, item := range items {
		if item.SourceUID == crossing.UID {
			found = true
		}
	}
	require.True(t, found)
}
