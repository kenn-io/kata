package dbtest

import (
	"crypto/ed25519"
	"crypto/rand"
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
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	authority, err := uid.New()
	require.NoError(t, err)
	pin := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: authority, KeyID: db.RootPublicKeyID(public), PublicKey: public}
	require.NoError(t, store.PinRootAuthority(ctx, pin))
	eventUID, err := uid.New()
	require.NoError(t, err)
	acceptedAt := time.Now().UTC().Truncate(time.Millisecond)
	receipt, err := db.SignRootReceipt(db.AttributionReceipt{
		Version: 1, ProjectUID: project.UID, EventUID: eventUID,
		ContentHash: strings.Repeat("a", 64), AuthorityUID: authority,
		AccountableActor: binding.Actor, SourceActor: "synthetic-author",
		IngressInstanceUID: authority, AcceptedAt: acceptedAt, ResetEpoch: 1,
		Sequence: 1, KeyID: pin.KeyID,
	}, private)
	require.NoError(t, err)
	state, err := store.DirectReceiptState(ctx, project.ID)
	require.NoError(t, err)
	require.False(t, state.Present)
	require.NoError(t, store.ApplyDirectReceiptPage(ctx, binding, state, &db.DirectReceiptPage{
		ProjectUID: project.UID, SignsDirect: true, KeyID: pin.KeyID,
		Receipts: []db.AttributionReceipt{receipt},
	}))
	state, err = store.DirectReceiptState(ctx, project.ID)
	require.NoError(t, err)
	require.True(t, state.Present)
	require.EqualValues(t, 1, state.Epoch)
	require.EqualValues(t, 1, state.Sequence)
	require.True(t, state.SignsDirect)
	got, err := store.AttributionReceiptsAfter(ctx, project.UID, 1, 0, 100, pin.KeyID)
	require.NoError(t, err)
	require.Equal(t, []db.AttributionReceipt{receipt}, got)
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
	got, err = store.AttributionReceiptsAfter(ctx, project.UID, 1, 0, 100)
	require.NoError(t, err)
	require.Equal(t, []db.AttributionReceipt{receipt}, got)
}
