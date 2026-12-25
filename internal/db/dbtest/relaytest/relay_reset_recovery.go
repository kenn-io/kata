package relaytest

import (
	"crypto/ed25519"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// RunRelayResetRecoveryDelivery checks event delivery after ordinary and recovery resets.
func RunRelayResetRecoveryDelivery(t *testing.T, store db.Storage) {
	for _, recovery := range []bool{false, true} {
		t.Run(map[bool]string{false: "ordinary", true: "recovery"}[recovery], func(t *testing.T) {
			ctx := t.Context()
			project, err := store.CreateProject(ctx, t.Name())
			require.NoError(t, err)
			_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			public, private, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			signer := db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}
			require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
			token, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: t.Name(), Actor: "member", AdminActor: "admin"})
			require.NoError(t, err)
			grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: token.ID, SpokeInstanceUID: "00000000000000000000000008", ProtocolVersion: db.RelayProtocolVersion, Token: t.Name() + "-child"})
			require.NoError(t, err)
			_, event, err := store.CreateIssue(feddb.WithRootAttribution(ctx, signer, "member"), db.CreateIssueParams{ProjectID: project.ID, Title: "Root edit", Author: "member"})
			require.NoError(t, err)
			binding := grant.Enrollment.RelayBindingUID
			request := ctx
			if recovery {
				request = feddb.WithRelayRequestedEpoch(ctx, 2)
			}
			checkpoint, err := store.(feddb.RelayResetStore).CreateRelayReset(request, binding, signer)
			require.NoError(t, err)
			_, found := supersededRecord(t, store, project.UID, binding)
			require.Equal(t, !recovery, found)
			pending, err := store.PendingRelayDeliveries(feddb.WithRelayRequestedEpoch(ctx, checkpoint.Translation.Authority.Epoch), binding, db.RelayStreamEvent, 100)
			require.NoError(t, err)
			found = false
			for _, envelope := range pending {
				found = found || envelope.SourceUID == event.UID
			}
			require.Equal(t, recovery, found)
		})
	}
}
