package storetest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
)

// R4/A7: local audit records cannot block shared content or replace root claims.
func TestRelaySyncAfterOrdinaryOperation(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, direction := range []string{"root", "relay"} {
			for _, action := range []string{"claim", "close-throttle", "rename", "detach-alias"} {
				t.Run(backend+"/"+direction+"/"+action, func(t *testing.T) {
					root := federationtest.NewRecoveryRoot(t, backend)
					personal := federationtest.NewRelayMatrixNode(t, backend, "personal-member")
					federationtest.EnrollRelayMatrixReplica(t, root, personal, "personal-alias", true)
					issue, _, err := root.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Ordinary work", Author: root.Account})
					require.NoError(t, err)
					federationtest.SyncRelayMatrixNode(t, personal)
					source, recipient := root, personal
					if direction == "relay" {
						source, recipient = personal, root
					}
					var claimUID string
					switch action {
					case "claim":
						// Claim requests always arbitrate at the root, including from a relay.
						status, claim := federationtest.RelayClaimAction(t, personal, issue.UID, "acquire", "cli")
						require.Equal(t, 200, status)
						require.True(t, claim.Granted)
						require.NotNil(t, claim.Lease)
						claimUID = claim.Lease.ClaimUID
					case "close-throttle":
						_, err = source.Store.InsertCloseThrottledEvent(t.Context(), issueIDForRelayMatrix(t, source, issue.UID), source.Account, db.CloseThrottledPayload{})
						require.NoError(t, err)
					case "detach-alias":
						const localPath = "local:///example-workspace/private-alias-canary"
						alias, err := source.Store.AttachAlias(t.Context(), source.Project.ID, localPath, "local")
						require.NoError(t, err)
						_, audit, err := source.Store.DetachProjectAlias(t.Context(), db.DetachAliasParams{ProjectID: source.Project.ID, AliasID: alias.ID, Actor: source.Account, Force: true})
						require.NoError(t, err)
						require.NotNil(t, audit)
						binding, err := personal.Store.FederationBindingByProject(t.Context(), personal.Project.ID)
						require.NoError(t, err)
						offered, err := source.Store.PendingRelayDeliveries(t.Context(), binding.RelayConfig.BindingUID, db.RelayStreamEvent, 32)
						require.NoError(t, err)
						for _, envelope := range offered {
							require.NotEqual(t, audit.UID, envelope.SourceUID, "local workspace alias must not be offered")
							require.NotContains(t, string(envelope.Body), localPath)
						}
					case "rename":
						_, _, _, err = source.Store.RenameProjectAndEvent(t.Context(), source.Project.ID, "renamed-shared-project", source.Account)
						require.NoError(t, err)
					}
					followup, _, err := source.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.Project.ID, Title: "Content after local audit", Author: source.Account})
					require.NoError(t, err)
					binding, err := personal.Store.FederationBindingByProject(t.Context(), personal.Project.ID)
					require.NoError(t, err)
					require.NoError(t, federation.SyncFederationOnce(t.Context(), personal.Store, binding, personal.Credential), "ordinary supported operation must not poison the event stream")
					mirrored, err := recipient.Store.IssueByUID(t.Context(), followup.UID, db.IncludeDeletedYes)
					require.NoError(t, err)
					require.Equal(t, followup.Title, mirrored.Title)
					unchanged, err := recipient.Store.ProjectByID(t.Context(), recipient.Project.ID)
					require.NoError(t, err)
					require.Equal(t, recipient.Project.Name, unchanged.Name, "local aliases remain local")
					if claimUID != "" {
						state, err := root.Store.ClaimStatusReadOnly(t.Context(), root.Project.ID, issue.UID, time.Now().UTC())
						require.NoError(t, err)
						require.True(t, state.Held)
						require.Equal(t, claimUID, state.Claim.ClaimUID)
					}
				})
			}
		}
	}
}
