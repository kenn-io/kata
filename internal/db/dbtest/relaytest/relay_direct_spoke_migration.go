package relaytest

import (
	"crypto/ed25519"
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/uid"
)

// RunRelayDirectSpokeMigration verifies both halves of migrating a direct spoke
// with cross-project links to negotiated relay:
//  1. A fresh relay enrollment for an instance that already authored events on
//     the root requires a signed reset so the enrolling instance recovers its
//     own history instead of losing it to self-origin outbox suppression.
//  2. A spoke migrating linked projects one at a time may install a direct-to-
//     root relay binding and accept root-authored links targeting a sibling
//     direct spoke on the same root hub, while still rejecting local writes,
//     non-root links, intermediate-relay hops, other hubs, and unbound peers.
func RunRelayDirectSpokeMigration(t *testing.T, root db.Storage, backend dbtest.Backend) {
	t.Run("fresh enrollment recovers prior spoke-origin history", func(t *testing.T) {
		runRelayFreshEnrollmentRecoversOwnHistory(t, root, backend)
	})
	t.Run("direct-to-root relay interoperates with same-hub direct spoke peer", func(t *testing.T) {
		runRelayDirectSpokePeerLinkInterop(t, backend)
	})
}

func runRelayFreshEnrollmentRecoversOwnHistory(t *testing.T, root db.Storage, backend dbtest.Backend) {
	ctx := t.Context()
	project, err := root.CreateProject(ctx, "spoke-history-project")
	require.NoError(t, err)
	_, err = root.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleHub,
		HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true,
	})
	require.NoError(t, err)
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	signer := db.RootAttributionSigner{AuthorityUID: root.InstanceUID(), PrivateKey: private}
	require.NoError(t, root.PinRootAuthority(ctx, db.RootKeyPin{
		ProjectUID: project.UID, AuthorityUID: root.InstanceUID(),
		KeyID: db.RootPublicKeyID(public), PublicKey: public,
	}))
	rootCtx := feddb.WithRootAttribution(ctx, signer, "member")
	rootIssue, _, err := root.CreateIssue(rootCtx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Root issue", Author: "member",
	})
	require.NoError(t, err)

	// Open a fresh replica whose instance UID previously pushed an issue and
	// comment to the root as a direct spoke, then lost or purged its local copy.
	replica := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, replica.Close()) })
	spokeUID := replica.InstanceUID()

	spokeIssueUID, err := uid.New()
	require.NoError(t, err)
	createdAt := time.Now().UTC().Add(-2 * time.Second)
	createEvent := dbtest.NewRemoteEvent(t, project, &spokeIssueUID, "issue.created", "member", spokeUID, createdAt.UnixMilli(),
		dbtest.IssueDocument(t, spokeIssueUID, jsontext.Value(`{"uid":"`+spokeIssueUID+`","title":"Spoke direct issue","body":"created as direct spoke","author":"member","status":"open","metadata":{},"created_at":"`+createdAt.Format(time.RFC3339Nano)+`"}`)))
	commentUID, err := uid.New()
	require.NoError(t, err)
	commentEvent := dbtest.NewRemoteEvent(t, project, &rootIssue.UID, "issue.commented", "member", spokeUID, createdAt.Add(100*time.Millisecond).UnixMilli(),
		jsontext.Value(`{"comment_uid":"`+commentUID+`","author":"member","body":"spoke comment on root issue"}`))
	_, err = root.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID:        project.ID,
		SpokeInstanceUID: spokeUID,
		Events: []db.FederationIngestEvent{
			{SourceEventID: 1, Event: createEvent},
			{SourceEventID: 2, Event: commentEvent},
		},
	})
	require.NoError(t, err)

	bindingUID, epoch := setupRelayHop(t, root, replica, project, "fresh-spoke-replica", false)
	bootstrap := root.(feddb.RelayResetBootstrapStore)
	needsReset, err := bootstrap.RelayEnrollmentNeedsReset(ctx, bindingUID)
	require.NoError(t, err)
	require.True(t, needsReset, "a fresh enrollment whose instance already authored root history must bootstrap via signed reset")

	features := feddb.WithRelayPeerEventFeatures(ctx, feddb.SupportedEventFeatures)
	pending, err := root.PendingRelayDeliveries(features, bindingUID, db.RelayStreamEvent, 100)
	require.NoError(t, err)
	require.Empty(t, pending, "epoch 1 must not be partially seeded without the enrolling instance's own events")

	checkpoint, err := root.(feddb.RelayResetStore).CreateRelayReset(features, bindingUID, signer)
	require.NoError(t, err)
	require.Equal(t, epoch+1, checkpoint.Translation.Authority.Epoch)
	require.NoError(t, replica.(feddb.RelayResetStore).InstallRelayReset(ctx, bindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation))

	// Activating the checkpoint epoch clears the bootstrap requirement.
	activeEpoch := checkpoint.Translation.Authority.Epoch
	_, err = root.PendingRelayDeliveries(feddb.WithRelayRequestedEpoch(features, activeEpoch), bindingUID, db.RelayStreamEvent, 100)
	require.NoError(t, err)
	needsReset, err = bootstrap.RelayEnrollmentNeedsReset(ctx, bindingUID)
	require.NoError(t, err)
	require.False(t, needsReset, "once the checkpoint epoch activates, normal sync must not loop on resets")

	recovered, err := replica.IssueByUID(ctx, spokeIssueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "Spoke direct issue", recovered.Title)
	recoveredRoot, err := replica.IssueByUID(ctx, rootIssue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	comments, err := replica.CommentsByIssue(ctx, recoveredRoot.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, commentUID, comments[0].UID)

	// A later edit/comment on the recovered issue from the root (or another peer)
	// must apply cleanly over epoch 2 without unknown-issue validation failure.
	rootSpokeIssue, err := root.IssueByUID(ctx, spokeIssueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	followUp, _, err := root.CreateComment(rootCtx, db.CreateCommentParams{
		IssueID: rootSpokeIssue.ID, Author: "other-member", Body: "comment after reconnect",
	})
	require.NoError(t, err)
	syncRelayHop(feddb.WithRelayRequestedEpoch(features, activeEpoch), t, root, replica, bindingUID, activeEpoch, db.RelayStreamEvent, db.RelayStreamReceipt)
	spokeComments, err := replica.CommentsByIssue(ctx, recovered.ID)
	require.NoError(t, err)
	require.Len(t, spokeComments, 1)
	require.Equal(t, followUp.UID, spokeComments[0].UID)

	// Negative control: a brand-new spoke with no prior root history must NOT
	// require a reset, even after it pushes its own new issue in epoch 1.
	freshPeer := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, freshPeer.Close()) })
	freshBinding, freshEpoch := setupRelayHop(t, root, freshPeer, project, "brand-new-spoke", false)
	needsReset, err = bootstrap.RelayEnrollmentNeedsReset(ctx, freshBinding)
	require.NoError(t, err)
	require.False(t, needsReset, "a brand-new spoke with no prior root history does not need a reset")
	syncRelayHop(features, t, root, freshPeer, freshBinding, freshEpoch, db.RelayStreamEvent, db.RelayStreamReceipt)
	freshProject, err := freshPeer.ProjectByUID(ctx, project.UID)
	require.NoError(t, err)
	_, _, err = freshPeer.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: freshProject.ID, Title: "New issue from brand-new spoke", Author: "member",
	})
	require.NoError(t, err)
	pushed, err := freshPeer.PendingRelayDeliveries(ctx, freshBinding, db.RelayStreamEvent, 100)
	require.NoError(t, err)
	require.NotEmpty(t, pushed)
	_, err = root.AcceptRelayDeliveries(rootCtx, freshBinding, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: pushed})
	require.NoError(t, err)
	last := pushed[len(pushed)-1]
	require.NoError(t, freshPeer.AckRelayDeliveries(ctx, freshBinding, freshEpoch, db.RelayStreamEvent, last.Sequence, last.Digest))
	needsReset, err = bootstrap.RelayEnrollmentNeedsReset(ctx, freshBinding)
	require.NoError(t, err)
	require.False(t, needsReset, "events pushed by the enrollment itself must not trigger a bootstrap reset")
}

func runRelayDirectSpokePeerLinkInterop(t *testing.T, backend dbtest.Backend) {
	ctx := t.Context()
	spoke := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, spoke.Close()) })

	rootUID, err := uid.New()
	require.NoError(t, err)
	intermediateUID, err := uid.New()
	require.NoError(t, err)
	otherPeerUID, err := uid.New()
	require.NoError(t, err)
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	// Create two direct spokes bound to the same root hub origin, linked by a
	// root-authored link, plus a third project on another hub and a local-only project.
	projA, err := spoke.CreateProject(ctx, "spoke-a")
	require.NoError(t, err)
	projB, err := spoke.CreateProject(ctx, "spoke-b")
	require.NoError(t, err)
	otherHub, err := spoke.CreateProject(ctx, "other-hub-project")
	require.NoError(t, err)
	localOnly, err := spoke.CreateProject(ctx, "local-only-project")
	require.NoError(t, err)

	for i, p := range []db.Project{projA, projB} {
		_, err = spoke.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: p.ID, Role: db.FederationRoleSpoke,
			HubURL: "https://hub.example", HubProjectID: int64(10 + i), HubProjectUID: p.UID,
			Actor: "member", PushEnabled: true, Enabled: true,
		})
		require.NoError(t, err)
	}
	_, err = spoke.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: otherHub.ID, Role: db.FederationRoleSpoke,
		HubURL: "https://other-hub.example", HubProjectID: 99, HubProjectUID: otherHub.UID,
		Actor: "member", PushEnabled: true, Enabled: true,
	})
	require.NoError(t, err)

	issueA, _, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projA.ID, Title: "Issue A", Author: "member"})
	require.NoError(t, err)
	issueB, _, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projB.ID, Title: "Issue B", Author: "member"})
	require.NoError(t, err)
	issueOtherHub, _, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: otherHub.ID, Title: "Other Hub Issue", Author: "member"})
	require.NoError(t, err)
	issueLocal, _, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: localOnly.ID, Title: "Local Issue", Author: "member"})
	require.NoError(t, err)

	// Root-authored cross-project link pulled by direct spoke-a.
	initialLink := dbtest.NewRemoteEvent(t, projA, &issueA.UID, "issue.linked", "member", rootUID, time.Now().UTC().UnixMilli(),
		jsontext.Value(`{"issue_uid":"`+issueA.UID+`","from_uid":"`+issueA.UID+`","to_uid":"`+issueB.UID+`","type":"related"}`))
	initialLink.RelatedIssueUID = &issueB.UID
	initialLink.ContentHash = dbtest.RemoteEventHash(t, initialLink)
	_, err = spoke.InsertRemoteEvents(ctx, projA.ID, []db.RemoteEvent{initialLink})
	require.NoError(t, err)
	require.NoError(t, spoke.MaterializeFederatedProject(ctx, projA.ID))
	require.Equal(t, []string{issueB.UID}, linkTargetUIDs(t, spoke, issueA.ID))

	require.NoError(t, spoke.PinRootAuthority(ctx, db.RootKeyPin{
		ProjectUID: projA.UID, AuthorityUID: rootUID,
		KeyID: db.RootPublicKeyID(public), PublicKey: public,
	}))

	// Connecting through an intermediate relay (UpstreamInstanceUID != AuthorityUID)
	// must NOT treat an unpinned direct spoke at the relay's URL as sharing the root.
	intermediateBindingUID, err := uid.New()
	require.NoError(t, err)
	_, err = spoke.SetRelayBindingConfig(ctx, projA.ID, db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion, BindingUID: intermediateBindingUID,
		UpstreamInstanceUID: intermediateUID, AuthorityUID: rootUID,
		HubPath: []string{rootUID, intermediateUID, spoke.InstanceUID()}, LocalActor: "member", ResetEpoch: 1,
	})
	require.ErrorIs(t, err, db.ErrFederationCrossProjectBoundary, "intermediate relay must not assume unpinned direct spoke shares its upstream root")

	// Direct-to-root relay binding SUCCEEDS while spoke-b is still a direct spoke on https://hub.example.
	bindingUID, err := uid.New()
	require.NoError(t, err)
	_, err = spoke.SetRelayBindingConfig(ctx, projA.ID, db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion, BindingUID: bindingUID,
		UpstreamInstanceUID: rootUID, AuthorityUID: rootUID,
		HubPath: []string{rootUID, spoke.InstanceUID()}, LocalActor: "member", ResetEpoch: 1,
	})
	require.NoError(t, err)

	// Local writes on the spoke still cannot author cross-project links involving a relayed project.
	_, err = spoke.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: issueA.ID, ToIssueID: issueB.ID, Type: "blocks", Author: "member",
	})
	require.ErrorIs(t, err, db.ErrFederationCrossProjectBoundary, "spokes must still refuse local cross-project link writes")

	// AcceptRelayDeliveries accepts a root-authored link targeting spoke-b while spoke-b is still a direct spoke.
	blocksLink := dbtest.NewRemoteEvent(t, projA, &issueA.UID, "issue.linked", "member", rootUID, time.Now().UTC().Add(time.Second).UnixMilli(),
		jsontext.Value(`{"issue_uid":"`+issueA.UID+`","from_uid":"`+issueA.UID+`","to_uid":"`+issueB.UID+`","type":"blocks"}`))
	blocksLink.RelatedIssueUID = &issueB.UID
	blocksLink.ContentHash = dbtest.RemoteEventHash(t, blocksLink)
	body, err := feddb.EncodeRelaySourceEvent(blocksLink)
	require.NoError(t, err)
	env, err := feddb.SealRelayEnvelope(db.RelayEnvelope{
		Version: db.RelayProtocolVersion, BindingUID: bindingUID,
		ProjectUID: projA.UID, AuthorityUID: rootUID,
		SenderInstanceUID: rootUID, ReceiverInstanceUID: spoke.InstanceUID(),
		Epoch: 1, Sequence: 1, Stream: db.RelayStreamEvent,
		Path: []string{rootUID}, SourceUID: blocksLink.EventUID,
		SourceHash: blocksLink.ContentHash, Body: body,
	})
	require.NoError(t, err)
	_, err = spoke.AcceptRelayDeliveries(ctx, bindingUID, db.RelayBatch{
		Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{env},
	})
	require.NoError(t, err, "root-authored link to sibling direct spoke on the same root must not quarantine")
	require.Len(t, linkTargetUIDs(t, spoke, issueA.ID), 2)

	// Non-root-authored link targeting spoke-b must still be rejected.
	forged := dbtest.NewRemoteEvent(t, projA, &issueA.UID, "issue.linked", "member", otherPeerUID, time.Now().UTC().Add(2*time.Second).UnixMilli(),
		jsontext.Value(`{"issue_uid":"`+issueA.UID+`","from_uid":"`+issueA.UID+`","to_uid":"`+issueB.UID+`","type":"parent"}`))
	forged.RelatedIssueUID = &issueB.UID
	forged.ContentHash = dbtest.RemoteEventHash(t, forged)
	forgedBody, err := feddb.EncodeRelaySourceEvent(forged)
	require.NoError(t, err)
	forgedEnv, err := feddb.SealRelayEnvelope(db.RelayEnvelope{
		Version: db.RelayProtocolVersion, BindingUID: bindingUID,
		ProjectUID: projA.UID, AuthorityUID: rootUID,
		SenderInstanceUID: rootUID, ReceiverInstanceUID: spoke.InstanceUID(),
		Epoch: 1, Sequence: 2, Stream: db.RelayStreamEvent,
		Path: []string{otherPeerUID, rootUID}, SourceUID: forged.EventUID,
		SourceHash: forged.ContentHash, Body: forgedBody,
	})
	require.NoError(t, err)
	_, err = spoke.AcceptRelayDeliveries(ctx, bindingUID, db.RelayBatch{
		Stream: db.RelayStreamEvent, After: 1, Envelopes: []db.RelayEnvelope{forgedEnv},
	})
	require.ErrorIs(t, err, db.ErrFederationIngestValidation, "non-root link to sibling direct spoke must still be rejected")

	// Root-authored links targeting a different hub or a local-only project must still be rejected.
	for name, target := range map[string]db.Issue{"other hub": issueOtherHub, "local only": issueLocal} {
		t.Run("rejects root link to "+name, func(t *testing.T) {
			bad := dbtest.NewRemoteEvent(t, projA, &issueA.UID, "issue.linked", "member", rootUID, time.Now().UTC().Add(3*time.Second).UnixMilli(),
				jsontext.Value(`{"issue_uid":"`+issueA.UID+`","from_uid":"`+issueA.UID+`","to_uid":"`+target.UID+`","type":"related"}`))
			bad.RelatedIssueUID = &target.UID
			bad.ContentHash = dbtest.RemoteEventHash(t, bad)
			badBody, err := feddb.EncodeRelaySourceEvent(bad)
			require.NoError(t, err)
			badEnv, err := feddb.SealRelayEnvelope(db.RelayEnvelope{
				Version: db.RelayProtocolVersion, BindingUID: bindingUID,
				ProjectUID: projA.UID, AuthorityUID: rootUID,
				SenderInstanceUID: rootUID, ReceiverInstanceUID: spoke.InstanceUID(),
				Epoch: 1, Sequence: 2, Stream: db.RelayStreamEvent,
				Path: []string{rootUID}, SourceUID: bad.EventUID,
				SourceHash: bad.ContentHash, Body: badBody,
			})
			require.NoError(t, err)
			_, err = spoke.AcceptRelayDeliveries(ctx, bindingUID, db.RelayBatch{
				Stream: db.RelayStreamEvent, After: 1, Envelopes: []db.RelayEnvelope{badEnv},
			})
			require.ErrorIs(t, err, db.ErrFederationIngestValidation)
		})
	}
}
