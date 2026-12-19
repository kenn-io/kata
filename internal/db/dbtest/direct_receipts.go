package dbtest

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json/jsontext"
	"errors"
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
