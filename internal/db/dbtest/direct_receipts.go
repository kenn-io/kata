package dbtest

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// RunDirectReceiptConformance keeps the receipt cursor and proof stream
// backend-neutral. The transport tests cover negotiation; this case focuses on
// receipt-first persistence, strict progress, replay and downgrade state.
func RunDirectReceiptConformance(t *testing.T, store db.Storage) {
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
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	authority, err := uid.New()
	require.NoError(t, err)
	pin := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: authority, KeyID: db.RootPublicKeyID(public), PublicKey: public}
	eventUID, err := uid.New()
	require.NoError(t, err)
	acceptedAt := time.Now().UTC().Truncate(time.Millisecond)
	receipt, err := db.SignRootReceipt(db.AttributionReceipt{
		Version: 1, ProjectUID: project.UID, EventUID: eventUID,
		ContentHash: strings.Repeat("a", 64), AuthorityUID: authority,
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
	secondUID, err := uid.New()
	require.NoError(t, err)
	second := receipt
	second.EventUID = secondUID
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
	_, err = db.DecodeDirectReceiptState(`{"version":2,"epoch":1,"sequence":0,"signs_direct":true,"more":false}`)
	require.ErrorContains(t, err, "unsupported direct receipt state version")
	badPage := &db.DirectReceiptPage{ProjectUID: project.UID, KeyID: pin.KeyID, Root: &pin, Receipts: []db.AttributionReceipt{receipt, missing}}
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
		Receipts: []db.AttributionReceipt{receipt},
	}))
	require.NoError(t, store.ApplyDirectReceiptPage(ctx, binding, state, &db.DirectReceiptPage{
		ProjectUID: project.UID, SignsDirect: false, KeyID: pin.KeyID,
		Receipts: []db.AttributionReceipt{},
	}))
	state, err = store.DirectReceiptState(ctx, project.ID)
	require.NoError(t, err)
	require.False(t, state.SignsDirect)
	pendingIssue, err = store.IssueByUID(ctx, pendingIssue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "legacy", pendingIssue.Verification)
	got, err = store.AttributionReceiptsAfter(ctx, project.UID, 1, 0, 100)
	require.NoError(t, err)
	require.Equal(t, []db.AttributionReceipt{receipt, second}, got)
	// A newly rotated hub must continue serving old-key receipts after the
	// client advertises the new key on the next page.
	hub, err := store.CreateProject(ctx, "direct-rotation-hub")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: hub.ID, Role: db.FederationRoleHub, HubProjectID: hub.ID, HubProjectUID: hub.UID, Enabled: true})
	require.NoError(t, err)
	oldPin := db.RootKeyPin{ProjectUID: hub.UID, AuthorityUID: store.InstanceUID(), KeyID: pin.KeyID, PublicKey: public}
	require.NoError(t, store.PinRootAuthority(ctx, oldPin))
	writeCtx := db.WithRootAttribution(ctx, db.RootAttributionSigner{AuthorityUID: oldPin.AuthorityUID, PrivateKey: private}, "member")
	for i := 0; i < 2; i++ {
		_, _, err = store.CreateIssue(writeCtx, db.CreateIssueParams{ProjectID: hub.ID, Title: "old-key issue", Author: "agent"})
		require.NoError(t, err)
	}
	newPublic, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	newPin := db.RootKeyPin{ProjectUID: hub.UID, AuthorityUID: oldPin.AuthorityUID, KeyID: db.RootPublicKeyID(newPublic), PublicKey: newPublic}
	transition, err := db.SignRootKeyTransition(oldPin, newPin, private)
	require.NoError(t, err)
	require.NoError(t, store.RotateRootAuthority(ctx, transition))
	params := db.FederationReadParams{ProjectID: hub.ID, Features: db.SupportedEventFeatures, Limit: 1, ReceiptOptIn: true, ReceiptEpoch: 1, ReceiptAuthorityUID: oldPin.AuthorityUID, ReceiptKeyID: newPin.KeyID}
	first, err := store.ReadFederation(ctx, params)
	require.NoError(t, err)
	require.Len(t, first.DirectReceipts.Receipts, 1)
	params.ReceiptAfter = first.DirectReceipts.Receipts[0].Sequence
	params.AfterID = first.NextAfterID
	nextPage, err := store.ReadFederation(ctx, params)
	require.NoError(t, err)
	require.Len(t, nextPage.DirectReceipts.Receipts, 1)
	require.Equal(t, oldPin.KeyID, nextPage.DirectReceipts.Receipts[0].KeyID)
	require.Greater(t, nextPage.DirectReceipts.Receipts[0].Sequence, params.ReceiptAfter)
	require.NotEmpty(t, nextPage.DirectReceipts.RootKeyTransitions)
	params.ReceiptAfter = nextPage.DirectReceipts.Receipts[0].Sequence
	params.AfterID = nextPage.NextAfterID
	idle, err := store.ReadFederation(ctx, params)
	require.NoError(t, err)
	require.Empty(t, idle.DirectReceipts.Receipts)
	require.Nil(t, idle.DirectReceipts.Root)
	require.Nil(t, idle.DirectReceipts.EnrollmentRoot)
	require.Empty(t, idle.DirectReceipts.RootKeyTransitions)

}
