package dbtest

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json/jsontext"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv/sqlcount"
	"go.kenn.io/kata/internal/uid"
)

// RunDirectReceiptQuietPoll checks the overlap cursor sent by a caught-up
// spoke. The store must be opened with statement counting enabled.
func RunDirectReceiptQuietPoll(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project := rootRecoveryHub(t, store, "quiet-hub")
	pin, private := rootRecoveryKey(t, store, project.UID)
	signed := db.WithRootAttribution(ctx, db.RootAttributionSigner{AuthorityUID: pin.AuthorityUID, PrivateKey: private}, "member")
	for _, title := range []string{"First", "Last"} {
		_, _, err := store.CreateIssue(signed, db.CreateIssueParams{ProjectID: project.ID, Author: "member", Title: title})
		require.NoError(t, err)
	}
	proof, err := store.AttributionReceiptsAfter(ctx, project.UID, 1, 0, 100)
	require.NoError(t, err)
	require.Len(t, proof, 2)
	head := proof[1]
	cursor, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	in := db.FederationReadParams{ProjectID: project.ID, Features: db.SupportedEventFeatures, AfterID: cursor, Limit: 1000}
	var count sqlcount.Counter
	_, err = store.ReadFederation(count.Context(ctx), in)
	require.NoError(t, err)
	eventOnly := count.Count()
	require.Positive(t, eventOnly)

	in.ReceiptOptIn, in.ReceiptAuthorityUID, in.ReceiptKeyID = true, pin.AuthorityUID, pin.KeyID
	in.ReceiptEpoch, in.ReceiptAfter = head.ResetEpoch, head.Sequence-1
	count.Reset()
	page, err := store.ReadFederation(count.Context(ctx), in)
	require.NoError(t, err)
	require.Empty(t, page.Events)
	require.Equal(t, &db.DirectReceiptPage{
		ProjectUID: project.UID, KeyID: pin.KeyID, SignsDirect: true, Receipts: []db.AttributionReceipt{head},
	}, page.DirectReceipts)
	require.Zero(t, count.Begins())
	require.Equal(t, eventOnly+1, count.Count())

	// A backlog must start at the requested cursor, even on a quiet event poll.
	in.ReceiptAfter = 0
	page, err = store.ReadFederation(ctx, in)
	require.NoError(t, err)
	require.Equal(t, proof, page.DirectReceipts.Receipts)

	// After rotation the overlap still needs the old key's signed path.
	next, _ := rootRecoveryKey(t, store, project.UID)
	transition, err := db.SignRootKeyTransition(pin, next, private)
	require.NoError(t, err)
	require.NoError(t, store.RotateRootAuthority(ctx, transition))
	in.ReceiptKeyID, in.ReceiptAfter = next.KeyID, head.Sequence-1
	page, err = store.ReadFederation(ctx, in)
	require.NoError(t, err)
	require.Equal(t, []db.AttributionReceipt{head}, page.DirectReceipts.Receipts)
	require.Equal(t, []db.RootKeyTransition{transition}, page.DirectReceipts.RootKeyTransitions)
}

func checkDirectReceiptSigning(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project := rootRecoveryHub(t, store, "direct-signing")
	pin, private := rootRecoveryKey(t, store, project.UID)
	require.NoError(t, store.PinRootAuthority(ctx, pin))
	spoke, err := uid.New()
	require.NoError(t, err)
	push := db.FederationIngestParams{
		ProjectID: project.ID, SpokeInstanceUID: spoke, BoundActor: "member",
		DirectSigner: &db.RootAttributionSigner{AuthorityUID: pin.AuthorityUID, PrivateKey: private},
	}
	for i := int64(1); i <= 2; i++ {
		issueUID, err := uid.New()
		require.NoError(t, err)
		ev := newRemoteEvent(t, project, &issueUID, "issue.created", push.BoundActor, spoke, 300+i,
			IssueDocument(t, issueUID, jsontext.Value(`{"uid":"`+issueUID+`","title":"Direct issue","author":"member","metadata":{}}`)))
		push.Events = append(push.Events, db.FederationIngestEvent{SourceEventID: i, Event: ev})
	}
	// A caller outside the daemon can supply a fence unrelated to membership.
	_, _, err = store.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{ProjectUID: project.UID, Visibility: "teams"}, "admin")
	require.NoError(t, err)
	fenced := db.WithTransactionFence(ctx, func(context.Context, db.Transaction) error { return nil })
	_, err = store.IngestFederationEvents(fenced, push)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, _, err = store.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{ProjectUID: project.UID, Visibility: "all"}, "admin")
	require.NoError(t, err)
	_, wrong := rootRecoveryKey(t, store, project.UID)
	push.DirectSigner.PrivateKey = wrong
	_, err = store.IngestFederationEvents(ctx, push)
	require.ErrorAs(t, err, new(*db.RootSigningKeyError))
	push.DirectSigner.PrivateKey = private
	result, err := store.IngestFederationEvents(ctx, push)
	require.NoError(t, err)
	require.Equal(t, 2, result.Accepted)
	receipts, err := store.AttributionReceiptsAfter(ctx, project.UID, 1, 0, 100)
	require.NoError(t, err)
	require.Len(t, receipts, 2)
	for i, receipt := range receipts {
		require.Equal(t, push.Events[i].Event.EventUID, receipt.EventUID)
		require.NoError(t, db.VerifyRootReceipt(pin, receipt))
	}
}

// RunDirectReceiptConformance keeps the receipt cursor and proof stream
// backend-neutral. The transport tests cover negotiation; this case focuses on
// receipt-first persistence, strict progress, replay and downgrade state.
func RunDirectReceiptConformance(t *testing.T, store db.Storage) {
	t.Run("signing authority", func(t *testing.T) { checkDirectReceiptSigning(t, store) })
	for _, scenario := range []string{"short tail", "pending after reset", "compacted proof"} {
		t.Run(scenario, func(t *testing.T) {
			checkDirectReceiptRecovery(t, store, scenario)
		})
	}
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "direct-receipt-project")
	require.NoError(t, err)
	binding := db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke,
		HubURL: "https://hub.synthetic", HubProjectID: 17, HubProjectUID: project.UID,
		Actor: "synthetic-member", Enabled: true, PushEnabled: true,
	}
	_, err = store.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	legacyIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Before negotiation", Author: "agent"})
	require.NoError(t, err)
	legacyIssue, err = store.IssueByUID(ctx, legacyIssue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "legacy", legacyIssue.Verification)
	pin, private := rootRecoveryKey(t, store, project.UID)
	authority, err := uid.New()
	require.NoError(t, err)
	pin.AuthorityUID = authority
	event := newRemoteEvent(t, project, nil, "issue.created", "synthetic-author", authority, 300, jsontext.Value(`{}`))
	acceptedAt := time.Now().UTC().Truncate(time.Millisecond)
	receipt, err := db.SignRootReceipt(db.AttributionReceipt{
		Version: 1, ProjectUID: project.UID, EventUID: event.EventUID,
		ContentHash: event.ContentHash, AuthorityUID: authority,
		AccountableActor: "synthetic-native-author", SourceActor: "synthetic-author",
		IngressInstanceUID: authority, AcceptedAt: acceptedAt, ResetEpoch: 1,
		Sequence: 1, KeyID: pin.KeyID,
	}, private)
	require.NoError(t, err)
	state, err := store.DirectReceiptState(ctx, project.ID)
	require.NoError(t, err)
	require.False(t, state.Present)
	// A malformed first page must roll back the enrolled root, earlier
	// receipts, and cursor, so a valid page can be retried.
	secondEvent := newRemoteEvent(t, project, nil, "issue.created", "synthetic-author", authority, 301, jsontext.Value(`{}`))
	second := receipt
	second.EventUID = secondEvent.EventUID
	second.ContentHash = secondEvent.ContentHash
	second.Sequence = 2
	second, err = db.SignRootReceipt(second, private)
	require.NoError(t, err)
	missing := second
	missing.Signature = append([]byte(nil), missing.Signature...)
	missing.Signature[0] ^= 1
	// Revoke access after the page was fetched; its project fence must reject it.
	accessCtx := db.WithAdditionalTransactionFence(ctx, store.ProjectAccessTransactionFence(binding.Actor, []string{project.UID}))
	_, _, err = store.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{ProjectUID: project.UID, Visibility: "teams"}, "admin")
	require.NoError(t, err)
	require.ErrorIs(t, store.ApplyDirectReceiptPage(accessCtx, binding, state, &db.DirectReceiptPage{ProjectUID: project.UID, KeyID: pin.KeyID, Root: &pin, Receipts: []db.AttributionReceipt{receipt}}), db.ErrNotFound)
	_, _, err = store.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{ProjectUID: project.UID, Visibility: "all"}, "admin")
	require.NoError(t, err)
	// An inherited authorization rejection must prevent every page mutation.
	denied := errors.New("access revoked")
	fenced := db.WithTransactionFence(ctx, func(context.Context, db.Transaction) error { return denied })
	require.ErrorIs(t, store.ApplyDirectReceiptPage(fenced, binding, state, &db.DirectReceiptPage{ProjectUID: project.UID, KeyID: pin.KeyID, Root: &pin, Receipts: []db.AttributionReceipt{receipt}}), denied)
	_, err = store.RootAuthority(ctx, project.UID)
	require.ErrorIs(t, err, db.ErrNotFound)
	unchangedDenied, err := store.DirectReceiptState(ctx, project.ID)
	require.NoError(t, err)
	require.False(t, unchangedDenied.Present)
	deniedReceipts, err := store.AttributionReceiptsAfter(ctx, project.UID, 1, 0, 100)
	require.NoError(t, err)
	require.Empty(t, deniedReceipts)
	badPage := &db.DirectReceiptPage{ProjectUID: project.UID, SignsDirect: true, KeyID: pin.KeyID, Root: &pin, Receipts: []db.AttributionReceipt{receipt, missing}}
	require.Error(t, store.ApplyDirectReceiptPage(ctx, binding, state, badPage))
	_, err = store.RootAuthority(ctx, project.UID)
	require.ErrorIs(t, err, db.ErrNotFound)
	unchanged, err := store.DirectReceiptState(ctx, project.ID)
	require.NoError(t, err)
	require.False(t, unchanged.Present)
	rolledBack, err := store.AttributionReceiptsAfter(ctx, project.UID, 1, 0, 100)
	require.NoError(t, err)
	require.Empty(t, rolledBack)
	require.NoError(t, store.ApplyDirectReceiptPage(ctx, binding, state, &db.DirectReceiptPage{
		ProjectUID: project.UID, SignsDirect: true, KeyID: pin.KeyID, Root: &pin,
		Receipts: []db.AttributionReceipt{receipt, second},
	}), "state=%+v first=%+v second=%+v", state, receipt, second)
	state, err = store.DirectReceiptState(ctx, project.ID)
	require.NoError(t, err)
	require.True(t, state.Present)
	require.EqualValues(t, 1, state.Epoch)
	require.EqualValues(t, 2, state.Sequence)
	require.True(t, state.SignsDirect)
	// A direct spoke retains its pin when an unsigned repin substitutes a key.
	replacementPublic, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	replacement := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: authority, KeyID: db.RootPublicKeyID(replacementPublic), PublicKey: replacementPublic}
	require.Error(t, store.ApplyDirectReceiptPage(ctx, binding, state, &db.DirectReceiptPage{ProjectUID: project.UID, KeyID: replacement.KeyID, Root: &replacement}))
	afterRefusal, err := store.DirectReceiptState(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, state, afterRefusal)
	activePin, err := store.RootAuthority(ctx, project.UID)
	require.NoError(t, err)
	require.Equal(t, pin, activePin)

	// A restored hub can reuse sequence 2 for a different accepted event.
	// Its overlap triggers a replay without discarding the previously verified proof.
	restoredEvent := newRemoteEvent(t, project, nil, "issue.created", "synthetic-author", authority, 302, jsontext.Value(`{}`))
	restored := second
	restored.EventUID, restored.ContentHash = restoredEvent.EventUID, restoredEvent.ContentHash
	restored, err = db.SignRootReceipt(restored, private)
	require.NoError(t, err)
	require.NoError(t, store.ApplyDirectReceiptPage(ctx, binding, state, &db.DirectReceiptPage{
		ProjectUID: project.UID, SignsDirect: true, KeyID: pin.KeyID, Overlap: true,
		Receipts: []db.AttributionReceipt{restored},
	}))
	state, err = store.DirectReceiptState(ctx, project.ID)
	require.NoError(t, err)
	require.EqualValues(t, 0, state.Sequence)
	require.True(t, state.More)
	require.True(t, state.Replay)
	badRestored := restored
	badRestored.Signature = append([]byte(nil), restored.Signature...)
	badRestored.Signature[0] ^= 1
	require.Error(t, store.ApplyDirectReceiptPage(ctx, binding, state, &db.DirectReceiptPage{
		ProjectUID: project.UID, SignsDirect: true, KeyID: pin.KeyID, Receipts: []db.AttributionReceipt{receipt, badRestored},
	}))
	require.NoError(t, store.ApplyDirectReceiptPage(ctx, binding, state, &db.DirectReceiptPage{
		ProjectUID: project.UID, SignsDirect: true, KeyID: pin.KeyID, Receipts: []db.AttributionReceipt{receipt, restored},
	}))
	state, err = store.DirectReceiptState(ctx, project.ID)
	require.NoError(t, err)
	require.EqualValues(t, 2, state.Sequence)
	require.False(t, state.Replay)
	second = restored

	got, err := store.AttributionReceiptsAfter(ctx, project.UID, 1, 0, 100, pin.KeyID)
	require.NoError(t, err)
	require.Equal(t, []db.AttributionReceipt{receipt, second}, got)
	pendingIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Before downgrade", Author: "agent"})
	require.NoError(t, err)
	pendingIssue, err = store.IssueByUID(ctx, pendingIssue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "pending", pendingIssue.Verification)
	// A replay starts from the current cursor and must not be accepted as a
	// second page, while a legacy downgrade retains the proof and clears the
	// negotiated signing flag.
	require.Error(t, store.ApplyDirectReceiptPage(ctx, binding, state, &db.DirectReceiptPage{
		ProjectUID: project.UID, SignsDirect: true, KeyID: pin.KeyID,
		Receipts: []db.AttributionReceipt{second},
	}))
	beforeDowngrade := state
	require.NoError(t, store.ApplyDirectReceiptPage(ctx, binding, state, &db.DirectReceiptPage{
		ProjectUID: project.UID, SignsDirect: false, KeyID: pin.KeyID,
		Receipts: []db.AttributionReceipt{},
	}))
	state, err = store.DirectReceiptState(ctx, project.ID)
	require.NoError(t, err)
	require.False(t, state.SignsDirect)
	require.Equal(t, beforeDowngrade.Epoch, state.Epoch)
	require.Equal(t, beforeDowngrade.Sequence, state.Sequence)
	pendingIssue, err = store.IssueByUID(ctx, pendingIssue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "legacy", pendingIssue.Verification)
	got, err = store.AttributionReceiptsAfter(ctx, project.UID, 1, 0, 100)
	require.NoError(t, err)
	require.Equal(t, []db.AttributionReceipt{receipt, second}, got)
	// Exercise decoding through the store against an unsupported persisted version.
	corruptCtx := db.WithTransactionFence(ctx, func(ctx context.Context, tx db.Transaction) error {
		_, err := tx.ExecContext(ctx, `UPDATE meta SET value=$1 WHERE key=$2`, `{"version":2,"epoch":1,"sequence":0,"signs_direct":true,"more":false}`, db.DirectReceiptMetadataKey(project.UID))
		return err
	})
	_, err = store.CreateProject(corruptCtx, "corrupt-state-fixture")
	require.NoError(t, err)
	_, err = store.DirectReceiptState(ctx, project.ID)
	require.ErrorContains(t, err, "unsupported direct receipt state version")
}

func checkDirectReceiptRecovery(t *testing.T, store db.Storage, scenario string) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "direct-"+strings.ReplaceAll(scenario, " ", "-"))
	require.NoError(t, err)
	binding, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubProjectUID: project.UID,
		HubURL: "https://hub.synthetic", HubProjectID: 17, Actor: "member", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	pin, private := rootRecoveryKey(t, store, project.UID)
	authority, err := uid.New()
	require.NoError(t, err)
	pin.AuthorityUID = authority
	root := rootResetFixture{t: t, project: project, pin: pin, private: private, rootUID: authority}
	apply := func(receipts ...db.AttributionReceipt) error {
		t.Helper()
		state, err := store.DirectReceiptState(ctx, project.ID)
		require.NoError(t, err)
		return store.ApplyDirectReceiptPage(ctx, binding, state, &db.DirectReceiptPage{
			ProjectUID: project.UID, SignsDirect: true, KeyID: pin.KeyID, Root: &pin,
			Overlap: state.Sequence > 0, Receipts: receipts,
		})
	}
	if scenario == "short tail" {
		first := root.created("First", 300, 1).receipt
		old := root.created("Old tail", 301, 2).receipt
		require.NoError(t, apply(first, old))
		tampered := old
		tampered.ContentHash = first.ContentHash
		require.Error(t, apply(tampered))
		require.NoError(t, apply()) // The restored root has no receipt at position two.
		require.NoError(t, apply(first))
		// Reuse happens on a later poll, after the shorter replay finished.
		reused := root.created("New tail", 302, 2).receipt
		bad := root.created("Invalid", 303, 3).receipt
		bad.Signature[0] ^= 1
		require.Error(t, apply(first, reused, bad))
		got, err := store.AttributionReceiptsAfter(ctx, project.UID, 1, 0, 10)
		require.NoError(t, err)
		require.Equal(t, []db.AttributionReceipt{first, old}, got)
		require.NoError(t, apply(first, reused))
		got, err = store.AttributionReceiptsAfter(ctx, project.UID, 1, 0, 10)
		require.NoError(t, err)
		require.Equal(t, []db.AttributionReceipt{first, reused}, got)
		return
	}

	require.NoError(t, apply())
	issue, created, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Local", Author: binding.Actor})
	require.NoError(t, err)
	comment, commented, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "Reply", Author: binding.Actor})
	require.NoError(t, err)
	sign := func(event db.Event, seq int64) db.AttributionReceipt {
		t.Helper()
		r, err := db.SignRootReceipt(db.AttributionReceipt{
			Version: 1, ProjectUID: project.UID, EventUID: event.UID, ContentHash: event.ContentHash,
			AuthorityUID: authority, AccountableActor: binding.Actor, SourceActor: event.Actor,
			IngressInstanceUID: store.InstanceUID(), AcceptedAt: time.Now().UTC(), ResetEpoch: 1,
			Sequence: seq, KeyID: pin.KeyID,
		}, private)
		require.NoError(t, err)
		return r
	}
	first, second := sign(created, 1), sign(commented, 2)
	require.NoError(t, store.AcknowledgeFederationPush(ctx, project.ID, commented.ID, nil))
	if scenario == "compacted proof" {
		require.NoError(t, apply(first, second))
	}
	require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 1, 0, store.InstanceUID(), commented.ID))
	for _, event := range []db.Event{created, commented} {
		_, err := store.EventsByUIDs(ctx, project.ID, []string{event.UID})
		require.ErrorIs(t, err, db.ErrNotFound)
	}
	snapshot := newRemoteEvent(t, project, &issue.UID, "issue.snapshot", "hub-actor", authority, 400, IssueDocument(t, issue.UID,
		jsontext.Value(`{"comments":[{"comment_uid":"`+comment.UID+`","author":"member","body":"Reply","created_at":"2026-05-23T12:00:00Z"}]}`)))
	inserted, err := store.InsertRemoteEvent(ctx, project.ID, snapshot)
	require.NoError(t, err)
	require.True(t, inserted)
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	if scenario == "compacted proof" {
		require.NoError(t, apply()) // Rewind, then reissue the compacted events at new positions.
		first, second = sign(created, 3), sign(commented, 4)
	} else {
		pending, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "pending", pending.Verification)
	}
	// Neither a snapshot nor a receipt for different bytes with the same
	// event UID can establish or replace a creation link.
	wrong := second
	wrong.ContentHash = first.ContentHash
	wrong, err = db.SignRootReceipt(wrong, private)
	require.NoError(t, err)
	require.ErrorIs(t, apply(first, wrong), db.ErrRemoteEventHashMismatch)
	require.NoError(t, apply(first, second))
	got, err := store.EntityAttribution(ctx, project.UID, "issue", issue.UID)
	require.NoError(t, err)
	require.Equal(t, first, got)
	got, err = store.EntityAttribution(ctx, project.UID, "comment", comment.UID)
	require.NoError(t, err)
	require.Equal(t, second, got)
	shown, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "verified", shown.Verification)
	comments, err := store.CommentsByIssue(ctx, shown.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "verified", comments[0].Verification)
}
