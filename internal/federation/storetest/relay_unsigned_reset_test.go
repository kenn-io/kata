package storetest

import (
	"crypto/ed25519"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation/federationtest"
)

// R4/A5: negotiated replicas require a verified root checkpoint and an
// authenticated hop translation. Legacy cursor numbers cannot authorize a reset.
func TestRelayRejectUnsignedReset(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, guarded := range []bool{false, true} {
			name := backend + "/unconditional"
			if guarded {
				name = backend + "/legacy_cursor_guard"
			}
			t.Run(name, func(t *testing.T) {
				root := federationtest.NewRelayMatrixNode(t, backend, "company-member")
				personal := federationtest.NewRelayMatrixNode(t, backend, "personal-member")
				project, err := root.Store.CreateProject(t.Context(), "shared-project")
				require.NoError(t, err)
				root.Project = project
				_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
				require.NoError(t, err)
				public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
				require.NoError(t, root.Store.PinRootAuthority(t.Context(), db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
				federationtest.EnrollRelayMatrixReplica(t, root, personal, "personal-alias", true)
				issue, source, err := personal.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: personal.Project.ID, Author: "source-agent", Title: "Keep pending work"})
				require.NoError(t, err)
				before, err := personal.Store.FederationBindingByProject(t.Context(), personal.Project.ID)
				require.NoError(t, err)
				offered, err := personal.Store.PendingRelayDeliveries(t.Context(), before.RelayConfig.BindingUID, db.RelayStreamEvent, 100)
				require.NoError(t, err)
				require.Len(t, offered, 1)
				if guarded {
					err = personal.Store.ResetFederatedProjectIfNoPendingPush(t.Context(), personal.Project.ID, 100, 100, personal.Store.InstanceUID(), source.ID)
				} else {
					err = personal.Store.ResetFederatedProject(t.Context(), personal.Project.ID, 100, 100)
				}
				require.ErrorIs(t, err, db.ErrRelayResetRequiresRootProof, "unsigned legacy reset must not clear a negotiated replica")
				retained, err := personal.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedYes)
				require.NoError(t, err)
				require.Equal(t, issue, retained)
				after, err := personal.Store.FederationBindingByProject(t.Context(), personal.Project.ID)
				require.NoError(t, err)
				require.Equal(t, before, after)
				retry, err := personal.Store.PendingRelayDeliveries(t.Context(), before.RelayConfig.BindingUID, db.RelayStreamEvent, 100)
				require.NoError(t, err)
				require.Equal(t, offered, retry, "refused reset preserves epoch, prefix and exact retry bytes")
			})
		}
	}
}
