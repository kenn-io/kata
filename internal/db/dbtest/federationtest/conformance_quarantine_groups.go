package federationtest

import (
	"crypto/ed25519"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// A direct spoke can hold several refused groups while other work moves on.
// Skipping one gives up exactly its events: an earlier change that still waits
// stays pending, also after the project switches to a relay. A relay delivers
// in order, so it never records a second quarantine behind the first.
func checkFederationQuarantineGroups(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 42, HubProjectUID: project.UID, Actor: "worker", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	events := make([]db.Event, 4)
	for i := range events {
		_, events[i], err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "task", Author: "worker"})
		require.NoError(t, err)
	}
	record := func(event db.Event, relayUID string) db.FederationQuarantine {
		t.Helper()
		row, err := store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
			ProjectID: project.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: event.ID, LastEventID: event.ID,
			EventUIDs: []string{event.UID}, Error: "refused", CreatedAt: time.Now().UTC(), RelayBindingUID: relayUID, RelayResetEpoch: int64(min(len(relayUID), 1)),
		})
		require.NoError(t, err)
		return row
	}
	skip := func(row db.FederationQuarantine) {
		t.Helper()
		_, err := store.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: row.ID, ProjectID: project.ID, Actor: "operator"})
		require.NoError(t, err)
	}
	state := func() (cursor int64, pending []string) {
		t.Helper()
		binding, err := store.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, err)
		waiting, err := store.PendingFederationPushEvents(ctx, project.ID, store.InstanceUID(), binding.PushCursorEventID, 10)
		require.NoError(t, err)
		for _, event := range waiting {
			pending = append(pending, event.UID)
		}
		return binding.PushCursorEventID, pending
	}

	second, third := record(events[1], ""), record(events[2], "")
	require.NotEqual(t, second.ID, third.ID)
	require.Equal(t, third.ID, record(events[2], "").ID, "a repeated refusal keeps its quarantine")
	oldest, err := store.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)
	require.Equal(t, second.ID, oldest.ID)

	neighbor, err := store.CreateProject(ctx, "neighbor-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: neighbor.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 43, HubProjectUID: neighbor.UID, Actor: "worker", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	var elsewhere db.FederationQuarantine
	for _, direction := range []db.FederationQuarantineDirection{db.FederationQuarantineDirectionPull, db.FederationQuarantineDirectionPush} {
		elsewhere, err = store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
			ProjectID: neighbor.ID, Direction: direction, FirstEventID: 1, LastEventID: 1, Error: "refused", CreatedAt: time.Now().UTC(),
		})
		require.NoError(t, err)
	}
	active := func() (ids []int64) {
		t.Helper()
		rows, err := store.ActiveFederationPushQuarantines(ctx)
		require.NoError(t, err)
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		return ids
	}
	require.Equal(t, []int64{second.ID, third.ID, elsewhere.ID}, active())

	skip(third)
	require.Equal(t, []int64{second.ID, elsewhere.ID}, active())
	cursor, pending := state()
	require.Zero(t, cursor)
	require.Equal(t, []string{events[0].UID, events[1].UID, events[3].UID}, pending)
	_, err = store.DisableFederationPushWhenSettled(ctx, project.ID, store.InstanceUID())
	require.ErrorIs(t, err, db.ErrFederationPushPending)
	require.ErrorIs(t, store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 1, 0, store.InstanceUID(), cursor), db.ErrFederationResetBlockedByQuarantine)

	publicKey, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	rootUID, relayUID := "00000000000000000000000002", "00000000000000000000000005"
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{
		ProjectUID: project.UID, AuthorityUID: rootUID, KeyID: db.RootPublicKeyID(publicKey), PublicKey: publicKey,
	}))
	_, err = store.SetRelayBindingConfig(ctx, project.ID, db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion, BindingUID: relayUID, UpstreamInstanceUID: rootUID, AuthorityUID: rootUID,
		HubPath: []string{rootUID, store.InstanceUID()}, LocalActor: "worker", ResetEpoch: 1,
	})
	require.NoError(t, err)
	deliveries, err := store.PendingRelayDeliveries(ctx, relayUID, db.RelayStreamEvent, 10)
	require.NoError(t, err)
	var relayed []string
	for _, delivery := range deliveries {
		relayed = append(relayed, delivery.SourceUID)
	}
	require.Equal(t, pending, relayed, "a relay sends what waits and not what was skipped")
	require.Equal(t, second.ID, record(events[3], relayUID).ID, "a relay keeps its first quarantine")
	return nil
}

// Skipping the last quarantine lets the cursor pass everything already sent.
func checkFederationQuarantineSkipFoldsCursor(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 42, HubProjectUID: project.UID, Actor: "worker", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	_, refused, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "refused", Author: "worker"})
	require.NoError(t, err)
	_, sent, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "sent", Author: "worker"})
	require.NoError(t, err)
	row, err := store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID: project.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: refused.ID, LastEventID: refused.ID,
		EventUIDs: []string{refused.UID}, Error: "refused", CreatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.NoError(t, store.AcknowledgeFederationPushEvents(ctx, project.ID, []string{sent.UID}))
	binding, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Less(t, binding.PushCursorEventID, refused.ID)
	_, err = store.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: row.ID, ProjectID: project.ID, Actor: "operator"})
	require.NoError(t, err)
	binding, err = store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, sent.ID, binding.PushCursorEventID)
	return nil
}
