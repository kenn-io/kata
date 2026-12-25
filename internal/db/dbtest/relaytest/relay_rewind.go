package relaytest

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/uid"
)

// RunRelayRewind checks that only the lost delivery suffix is reopened.
func RunRelayRewind(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "relay-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: project.UID, Actor: "member", PushEnabled: true, Enabled: true})
	require.NoError(t, err)
	rootUID := "00000000000000000000000002"
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	pin := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: rootUID, KeyID: db.RootPublicKeyID(public), PublicKey: public}
	require.NoError(t, store.PinRootAuthority(ctx, pin))
	bindingUID, err := uid.New()
	require.NoError(t, err)
	_, err = store.SetRelayBindingConfig(ctx, project.ID, db.RelayBindingConfig{ProtocolVersion: db.RelayProtocolVersion, BindingUID: bindingUID, UpstreamInstanceUID: rootUID, AuthorityUID: rootUID, HubPath: []string{rootUID, store.InstanceUID()}, LocalActor: "member", ResetEpoch: 1})
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "First edit", Author: "member"})
	require.NoError(t, err)
	issue, event, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Second edit", Author: "member"})
	require.NoError(t, err)
	offered, err := store.PendingRelayDeliveries(ctx, bindingUID, db.RelayStreamEvent, 10)
	require.NoError(t, err)
	require.Len(t, offered, 2)
	require.NoError(t, store.AckRelayDeliveries(ctx, bindingUID, 1, db.RelayStreamEvent, offered[1].Sequence, offered[1].Digest))
	receipt, err := feddb.SignRootReceipt(db.AttributionReceipt{Version: 1, ProjectUID: project.UID, EventUID: event.UID, ContentHash: event.ContentHash, AuthorityUID: rootUID, KeyID: pin.KeyID, AccountableActor: "member", SourceActor: event.Actor, IngressInstanceUID: store.InstanceUID(), AcceptedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ResetEpoch: 1, Sequence: 1}, private)
	require.NoError(t, err)
	require.NoError(t, store.ApplyUpstreamAttribution(ctx, pin, receipt))
	creator, err := store.EntityAttribution(ctx, project.UID, "issue", issue.UID)
	require.NoError(t, err)
	require.Equal(t, receipt, creator)
	execer := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	})
	key := feddb.DisplacedRelayReceiptKey(project.UID, offered[1].SourceUID)
	rawReceipt, err := json.Marshal(receipt)
	require.NoError(t, err)
	_, err = execer.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2)`, key, string(rawReceipt))
	require.NoError(t, err)
	count, err := store.RewindRelayDeliveries(ctx, bindingUID, 1, offered[0].Sequence)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	var proof string
	require.NoError(t, execer.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, key).Scan(&proof))
	require.Equal(t, string(rawReceipt), proof)
	creator, err = store.EntityAttribution(ctx, project.UID, "issue", issue.UID)
	require.NoError(t, err)
	require.Equal(t, receipt, creator)
	require.NoError(t, db.VerifyRootReceipt(pin, creator))
	through, err := store.RelayAcknowledgedThrough(ctx, bindingUID, 1, db.RelayStreamEvent)
	require.NoError(t, err)
	require.Equal(t, offered[0].Sequence, through)
	reopened, err := store.PendingRelayDeliveries(ctx, bindingUID, db.RelayStreamEvent, 10)
	require.NoError(t, err)
	require.Equal(t, offered[1:], reopened)
	require.NoError(t, store.AckRelayDeliveries(ctx, bindingUID, 1, db.RelayStreamEvent, offered[1].Sequence, offered[1].Digest))

	// Model a relay that installed later resets while retaining its first epoch.
	binding, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	binding.RelayConfig.ResetEpoch = 3
	rawConfig, err := feddb.EncodeRelayBindingConfig(binding.RelayConfig)
	require.NoError(t, err)
	if rawConfig == nil {
		t.Fatal("relay binding config is missing")
		return
	}
	_, err = execer.ExecContext(ctx, `UPDATE federation_bindings SET relay_config=$1 WHERE project_id=$2`, *rawConfig, project.ID)
	require.NoError(t, err)
	count, err = store.RewindRelayDeliveries(ctx, bindingUID, 1, 0)
	require.NoError(t, err)
	require.Equal(t, 2, count)
	reopened, err = store.PendingRelayDeliveries(feddb.WithRelayRequestedEpoch(ctx, 1), bindingUID, db.RelayStreamEvent, 10)
	require.NoError(t, err)
	require.Equal(t, offered, reopened)
	require.NoError(t, store.AckRelayDeliveries(ctx, bindingUID, 1, db.RelayStreamEvent, offered[1].Sequence, offered[1].Digest))
	for _, epoch := range []int64{0, 4} {
		_, err := store.RewindRelayDeliveries(ctx, bindingUID, epoch, 0)
		require.Error(t, err)
		require.Error(t, store.AckRelayDeliveries(ctx, bindingUID, epoch, db.RelayStreamEvent, offered[1].Sequence, offered[1].Digest))
		pending, err := store.PendingRelayDeliveries(feddb.WithRelayRequestedEpoch(ctx, epoch), bindingUID, db.RelayStreamEvent, 10)
		require.NoError(t, err)
		require.Empty(t, pending)
	}
}
