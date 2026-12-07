package dbtest

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// RunRelayResetRetainedCheckpointWorkflows covers workflow history that only a
// retained signed checkpoint still holds, as after an owner restore. A root
// refuses to disclose it to a peer that cannot read it before preparing any
// reset state, and a relay refuses to replace it with a newer checkpoint.
func RunRelayResetRetainedCheckpointWorkflows(t *testing.T, root db.Storage, openDownstream func(*testing.T) db.Storage) {
	ctx := t.Context()
	fixture := newRelayLinkBoundaryFixture(t, root, "retained-checkpoint-project", true)
	_, workflow := nativeFederationDefinitions(t, root, fixture.project)
	resetter := root.(db.RelayResetStore)
	type sqlStore interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}

	t.Run("root discloses retained argv checkpoint", func(t *testing.T) {
		peer, err := uid.New()
		require.NoError(t, err)
		//nolint:gosec // This is a deterministic fixture credential, never an operational secret.
		grant, err := root.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: fixture.project.ID, ParentTokenID: fixture.parentTokenID, SpokeInstanceUID: peer, ProtocolVersion: db.RelayProtocolVersion, Token: "retained-checkpoint-fixture-token"})
		require.NoError(t, err)
		binding := grant.Enrollment.RelayBindingUID
		capable := db.WithRelayPeerEventFeatures(ctx, db.MergeEventFeatures(db.SupportedEventFeatures, db.CronWorkflowArgvEventFeature))
		_, err = resetter.CreateRelayReset(capable, binding, fixture.signer)
		require.NoError(t, err)
		// An owner restore brings back a checkpoint a newer root signed with argv.
		q := root.(sqlStore)
		key := db.RelayResetMetadataPrefix + fixture.project.UID + "." + binding
		var raw string
		require.NoError(t, q.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, key).Scan(&raw))
		restored := retainedWorkflowCheckpoint(t, raw, workflow.UID, argvDefinition, fixture.signer.PrivateKey)
		_, err = q.ExecContext(ctx, `UPDATE meta SET value=$1 WHERE key=$2`, restored, key)
		require.NoError(t, err)
		before := relayStateForBinding(t, root, binding)
		_, err = resetter.CreateRelayReset(db.WithRelayPeerEventFeatures(ctx, db.SupportedEventFeatures), binding, fixture.signer)
		require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures, "the store refuses before the handler sees the checkpoint")
		require.Equal(t, before, relayStateForBinding(t, root, binding))
		var kept string
		require.NoError(t, q.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, key).Scan(&kept))
		require.Equal(t, restored, kept)
		_, err = resetter.CreateRelayReset(capable, binding, fixture.signer)
		require.NoError(t, err, "a peer advertising argv still receives the retained checkpoint")
		// A later definition version is held for every peer.
		later := retainedWorkflowCheckpoint(t, raw, workflow.UID, `{"version":2,"steps":[{"key":"inspect","kind":"command","command":"git status"}]}`, fixture.signer.PrivateKey)
		_, err = q.ExecContext(ctx, `UPDATE meta SET value=$1 WHERE key=$2`, later, key)
		require.NoError(t, err)
		_, err = resetter.CreateRelayReset(capable, binding, fixture.signer)
		require.ErrorIs(t, err, db.ErrHeldWorkflowEvidence)
	})

	t.Run("relay keeps retained argv checkpoint", func(t *testing.T) {
		downstream := openDownstream(t)
		grant, err := root.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: fixture.project.ID, ParentTokenID: fixture.parentTokenID, SpokeInstanceUID: downstream.InstanceUID(), ProtocolVersion: db.RelayProtocolVersion})
		require.NoError(t, err)
		binding := grant.Enrollment.RelayBindingUID
		checkpoint, err := resetter.CreateRelayReset(ctx, binding, fixture.signer)
		require.NoError(t, err)
		pin, err := root.RootAuthority(ctx, fixture.project.UID)
		require.NoError(t, err)
		replica, err := downstream.CreateProjectWithUID(ctx, "spoke-project", fixture.project.UID)
		require.NoError(t, err)
		require.NoError(t, downstream.PinRootAuthority(ctx, pin))
		_, err = downstream.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: replica.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: fixture.project.ID, HubProjectUID: fixture.project.UID, Actor: "relay-member", Enabled: true, PushEnabled: true})
		require.NoError(t, err)
		_, err = downstream.SetRelayBindingConfig(ctx, replica.ID, db.RelayBindingConfig{ProtocolVersion: db.RelayProtocolVersion, BindingUID: binding, AuthorityUID: root.InstanceUID(), UpstreamInstanceUID: root.InstanceUID(), HubPath: []string{root.InstanceUID(), downstream.InstanceUID()}, LocalActor: "relay-member", ResetEpoch: 1})
		require.NoError(t, err)
		installer := downstream.(db.RelayResetStore)
		require.NoError(t, installer.InstallRelayReset(ctx, binding, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation))
		bindingBefore, err := downstream.FederationBindingByProject(ctx, replica.ID)
		require.NoError(t, err)

		next := checkpoint
		next.Manifest.ResetEpoch++
		next.Manifest.SnapshotUID, err = uid.New()
		require.NoError(t, err)
		next.Manifest, err = db.SignRootResetManifest(next.Manifest, next.Snapshot, fixture.signer.PrivateKey)
		require.NoError(t, err)
		next.Translation.Authority.Epoch++
		next.Translation.SnapshotUID = next.Manifest.SnapshotUID
		next.Translation.SnapshotDigest = next.Manifest.SnapshotDigest

		dq := downstream.(sqlStore)
		key := db.RelayResetMetadataPrefix + fixture.project.UID
		var installed string
		require.NoError(t, dq.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, key).Scan(&installed))
		restored := retainedWorkflowCheckpoint(t, installed, workflow.UID, argvDefinition, fixture.signer.PrivateKey)
		_, err = dq.ExecContext(ctx, `UPDATE meta SET value=$1 WHERE key=$2`, restored, key)
		require.NoError(t, err)
		require.ErrorIs(t, installer.InstallRelayReset(ctx, binding, next.Manifest, next.Snapshot, next.Translation), db.ErrFederationIngestValidation)
		var kept string
		require.NoError(t, dq.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, key).Scan(&kept))
		require.Equal(t, restored, kept, "the refused install keeps the retained checkpoint")
		bindingAfter, err := downstream.FederationBindingByProject(ctx, replica.ID)
		require.NoError(t, err)
		require.Equal(t, bindingBefore, bindingAfter, "the refused install keeps the upstream epoch and cursors")

		_, err = dq.ExecContext(ctx, `UPDATE meta SET value=$1 WHERE key=$2`, installed, key)
		require.NoError(t, err)
		require.NoError(t, installer.InstallRelayReset(ctx, binding, next.Manifest, next.Snapshot, next.Translation), "the same checkpoint installs over representable history")
	})
}

const argvDefinition = `{"version":1,"steps":[{"key":"literal","kind":"argv","argv":["true"]}]}`

// retainedWorkflowCheckpoint rewrites the workflow's current-state record in a
// retained checkpoint to a definition this version cannot decode, signed as a
// newer root would have signed it.
func retainedWorkflowCheckpoint(t *testing.T, raw, workflowUID, definition string, key ed25519.PrivateKey) string {
	t.Helper()
	var checkpoint db.RelayResetCheckpoint
	require.NoError(t, json.Unmarshal([]byte(raw), &checkpoint))
	var sources [][]byte
	require.NoError(t, json.Unmarshal(checkpoint.Snapshot.Entities, &sources))
	changed := false
	for i, body := range sources {
		event, err := db.DecodeRelaySourceEvent(body)
		require.NoError(t, err)
		if event.Type != "cron.workflow.snapshot" {
			continue
		}
		var fields map[string]jsontext.Value
		require.NoError(t, json.Unmarshal(event.Payload, &fields))
		if fields == nil {
			t.Fatal("expected workflow snapshot payload object")
		}
		require.Contains(t, string(event.Payload), workflowUID)
		fields["definition"] = jsontext.Value(definition)
		event.Payload, err = json.Marshal(fields)
		require.NoError(t, err)
		resignNativeEvent(t, &event)
		sources[i], err = db.EncodeRelaySourceEvent(event)
		require.NoError(t, err)
		changed = true
	}
	require.True(t, changed, "the checkpoint carries the workflow's current state")
	entities, err := json.Marshal(sources)
	require.NoError(t, err)
	checkpoint.Snapshot.Entities = entities
	checkpoint.Manifest, err = db.SignRootResetManifest(checkpoint.Manifest, checkpoint.Snapshot, key)
	require.NoError(t, err)
	checkpoint.Translation.SnapshotDigest = checkpoint.Manifest.SnapshotDigest
	encoded, err := json.Marshal(checkpoint)
	require.NoError(t, err)
	return string(encoded)
}
