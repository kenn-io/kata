package dbtest

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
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
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: rootUID, KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	bindingUID, err := uid.New()
	require.NoError(t, err)
	_, err = store.SetRelayBindingConfig(ctx, project.ID, db.RelayBindingConfig{ProtocolVersion: db.RelayProtocolVersion, BindingUID: bindingUID, UpstreamInstanceUID: rootUID, AuthorityUID: rootUID, HubPath: []string{rootUID, store.InstanceUID()}, LocalActor: "member", ResetEpoch: 1})
	require.NoError(t, err)
	for _, title := range []string{"First edit", "Second edit"} {
		_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "member"})
		require.NoError(t, err)
	}
	offered, err := store.PendingRelayDeliveries(ctx, bindingUID, db.RelayStreamEvent, 10)
	require.NoError(t, err)
	require.Len(t, offered, 2)
	require.NoError(t, store.AckRelayDeliveries(ctx, bindingUID, 1, db.RelayStreamEvent, offered[1].Sequence, offered[1].Digest))
	execer := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	})
	key := db.DisplacedRelayReceiptKey(project.UID, offered[1].SourceUID)
	_, err = execer.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2)`, key, "retained proof")
	require.NoError(t, err)
	_, err = execer.ExecContext(ctx, `INSERT INTO federation_event_provenance(project_uid,event_uid,content_hash,reset_epoch,sequence,key_id,receipt) VALUES($1,$2,$3,$4,$5,$6,$7)`, project.UID, offered[1].SourceUID, offered[1].SourceHash, 1, 1, db.RootPublicKeyID(public), "receipt")
	require.NoError(t, err)
	count, err := store.RewindRelayDeliveries(ctx, bindingUID, 1, offered[0].Sequence)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	var proof string
	require.NoError(t, execer.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, key).Scan(&proof))
	require.Equal(t, "retained proof", proof)
	require.NoError(t, execer.QueryRowContext(ctx, `SELECT receipt FROM federation_event_provenance WHERE project_uid=$1 AND event_uid=$2`, project.UID, offered[1].SourceUID).Scan(&proof))
	require.Equal(t, "receipt", proof)
	through, err := store.RelayAcknowledgedThrough(ctx, bindingUID, 1, db.RelayStreamEvent)
	require.NoError(t, err)
	require.Equal(t, offered[0].Sequence, through)
	reopened, err := store.PendingRelayDeliveries(ctx, bindingUID, db.RelayStreamEvent, 10)
	require.NoError(t, err)
	require.Equal(t, offered[1:], reopened)
}
