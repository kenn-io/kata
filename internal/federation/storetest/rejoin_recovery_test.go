package storetest

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/jsonl"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func exportNodeBackupBytes(t *testing.T, store db.Storage) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, jsonl.Export(t.Context(), store, &buf, jsonl.ExportOptions{IncludeDeleted: true}))
	return buf.Bytes()
}

func restoreHubFromBackup(t *testing.T, root *federationtest.RelayMatrixNode, backend string, backup []byte, opts jsonl.ImportOptions) {
	t.Helper()
	restored := newRelayBackupRestoreStore(t, backend)
	opts.RequireFreshTarget = true
	require.NoError(t, jsonl.ImportWithOptions(t.Context(), bytes.NewReader(backup), restored, opts))
	root.Store = restored
	root.Serve(t)
}

func enrollRelayGrant(t *testing.T, upstream, local *federationtest.RelayMatrixNode, serveDownstream bool) api.FederationEnrollmentOut {
	t.Helper()
	apiClient, err := kataclient.NewWithBearer(t.Context(), upstream.HTTP.URL, upstream.UserToken)
	require.NoError(t, err)
	resp, err := apiClient.CreateFederationEnrollmentWithResponse(t.Context(), &generated.CreateFederationEnrollmentRequestOptions{
		Body: &generated.CreateFederationEnrollmentBody{
			ProjectID:        upstream.Project.ID,
			SpokeInstanceUID: local.Store.InstanceUID(),
			Capabilities:     "claim,pull,push",
			Relay:            &generated.RelayEnrollmentOptions{ProtocolVersion: 1, ServeDownstream: &serveDownstream},
		},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	var grant api.FederationEnrollmentOut
	require.NoError(t, json.Unmarshal(resp.Body, &grant))
	require.NotNil(t, grant.Relay)
	return grant
}

func enrollDirectSpoke(t *testing.T, hub, spoke *federationtest.RelayMatrixNode, alias string) config.FederationCredential {
	t.Helper()
	ctx := t.Context()
	grant, err := hub.Store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spoke.Store.InstanceUID(),
		ProjectID:        &hub.Project.ID,
		Capabilities:     "pull,push",
		Actor:            hub.Account,
	})
	require.NoError(t, err)
	hubBinding, err := hub.Store.FederationBindingByProject(ctx, hub.Project.ID)
	require.NoError(t, err)
	proj, err := spoke.Store.CreateProjectWithUID(ctx, alias, hub.Project.UID)
	require.NoError(t, err)
	spoke.Project = proj
	_, err = spoke.Store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            proj.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hub.HTTP.URL,
		HubProjectID:         hub.Project.ID,
		HubProjectUID:        hub.Project.UID,
		ReplayHorizonEventID: hubBinding.ReplayHorizonEventID,
		Actor:                grant.Enrollment.Actor,
		Enabled:              true,
		PushEnabled:          true,
	})
	require.NoError(t, err)
	cred := config.FederationCredential{
		HubURL:       hub.HTTP.URL,
		HubProjectID: hub.Project.ID,
		Token:        grant.Token,
		Actor:        grant.Enrollment.Actor,
		Capabilities: grant.Enrollment.Capabilities,
	}
	spoke.Credential = cred
	require.NoError(t, spoke.Credentials.StoreFederationCredential(ctx, proj.UID, cred))
	return cred
}

func assertOlderClientGetsWithdrawnHint(t *testing.T, serverURL string, projectID int64, oldToken string) {
	t.Helper()
	for _, suffix := range []string{"/federation/metadata", "/federation/events"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, serverURL+"/api/v1/projects/"+int64Str(projectID)+suffix, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+oldToken)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, err)
		require.Equal(t, http.StatusForbidden, resp.StatusCode, string(body))
		require.Contains(t, string(body), httpd.FederationAccessWithdrawnHint)
	}
}

func int64Str(v int64) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func verifyBackupContainsIssue(t *testing.T, backupPath, instanceUID, issueUID string) {
	t.Helper()
	raw, err := os.ReadFile(backupPath) //nolint:gosec // test temp backup path
	require.NoError(t, err)
	require.NoError(t, jsonl.ValidateBackup(t.Context(), bytes.NewReader(raw), instanceUID))
	require.Contains(t, string(raw), issueUID)
}

func TestImportEnrollmentChoiceAndOfflineRevokeAll(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			_, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Queued before backup", Author: root.Account,
			})
			require.NoError(t, err)
			require.NotEmpty(t, collectRelayOutbox(t, root.Store))

			backup := exportNodeBackupBytes(t, root.Store)

			// Refuses ordinary restore without an explicit choice.
			refused := newRelayBackupRestoreStore(t, backend)
			err = jsonl.ImportWithOptions(ctx, bytes.NewReader(backup), refused, jsonl.ImportOptions{
				RequireFreshTarget:      true,
				RequireEnrollmentChoice: true,
			})
			require.ErrorIs(t, err, jsonl.ErrEnrollmentChoiceRequired)
			require.ErrorContains(t, err, "--revoke-connections")
			require.ErrorContains(t, err, "--keep-connections")

			// Real restore (--revoke-connections) revokes every enrollment and drops queued relay state atomically.
			revokedStore := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, jsonl.ImportWithOptions(ctx, bytes.NewReader(backup), revokedStore, jsonl.ImportOptions{
				RequireFreshTarget:      true,
				RequireEnrollmentChoice: true,
				RevokeActiveEnrollments: true,
			}))
			enrollments, err := revokedStore.ListFederationEnrollments(ctx)
			require.NoError(t, err)
			require.NotEmpty(t, enrollments)
			for _, e := range enrollments {
				require.NotNil(t, e.RevokedAt)
			}
			require.Empty(t, collectRelayOutbox(t, revokedStore))
			_, authErr := revokedStore.AuthorizeFederationToken(ctx, relay.Credential.Token, root.Project.ID, "pull")
			require.ErrorIs(t, authErr, db.ErrNotFound)

			// Hardware move (--keep-connections) preserves active enrollments.
			keptStore := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, jsonl.ImportWithOptions(ctx, bytes.NewReader(backup), keptStore, jsonl.ImportOptions{
				RequireFreshTarget:      true,
				RequireEnrollmentChoice: true,
				KeepActiveEnrollments:   true,
			}))
			_, authErr = keptStore.AuthorizeFederationToken(ctx, relay.Credential.Token, root.Project.ID, "pull")
			require.NoError(t, authErr)

			// Offline revoke-all revokes all active enrollments on a copied database.
			n, err := federation.RevokeAllActiveEnrollments(ctx, keptStore)
			require.NoError(t, err)
			require.Equal(t, 1, n)
			require.Empty(t, collectRelayOutbox(t, keptStore))
			_, authErr = keptStore.AuthorizeFederationToken(ctx, relay.Credential.Token, root.Project.ID, "pull")
			require.ErrorIs(t, authErr, db.ErrNotFound)
		})
	}
}

func TestRejoinDirectSpokeAndOlderClient(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			oldCred := enrollDirectSpoke(t, root, spoke, "spoke-project")
			alias, err := spoke.Store.AttachAlias(ctx, spoke.Project.ID, "git:example.com/org/spoke", "git")
			require.NoError(t, err)

			kept, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Kept before backup", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)
			backup := exportNodeBackupBytes(t, root.Store)

			lost, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Lost in restore", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)
			localPending, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Unaccepted local work", Author: spoke.Account,
			})
			require.NoError(t, err)

			// Restore hub with revoked enrollments.
			restoreHubFromBackup(t, root, backend, backup, jsonl.ImportOptions{
				RequireEnrollmentChoice: true,
				RevokeActiveEnrollments: true,
			})
			afterRestore, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Created after restore", Author: root.Account,
			})
			require.NoError(t, err)

			// Older client and direct spoke both stop with the withdrawn-access hint.
			assertOlderClientGetsWithdrawnHint(t, root.HTTP.URL, root.Project.ID, oldCred.Token)
			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			syncErr := federation.SyncFederationOnce(ctx, spoke.Store, binding, oldCred)
			require.ErrorContains(t, syncErr, httpd.FederationAccessWithdrawnHint)

			// InspectRejoin lists known pending local changes.
			stateDir := filepath.Join(t.TempDir(), "rejoin-state")
			preview, err := federation.InspectRejoin(ctx, spoke.Store, spoke.Project.Name, stateDir)
			require.NoError(t, err)
			require.False(t, preview.IsRelay)
			require.NotEmpty(t, preview.KnownPendingChanges)

			// Issue fresh enrollment on restored hub and run Rejoin.
			freshGrant, err := root.Store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
				SpokeInstanceUID: spoke.Store.InstanceUID(),
				ProjectID:        &root.Project.ID,
				Capabilities:     "pull,push",
				Actor:            root.Account,
			})
			require.NoError(t, err)
			res, err := federation.Rejoin(ctx, spoke.Store, spoke.Credentials, federation.RejoinOptions{
				ProjectName:  spoke.Project.Name,
				HubURL:       root.HTTP.URL,
				HubProjectID: root.Project.ID,
				Token:        freshGrant.Token,
				Actor:        freshGrant.Enrollment.Actor,
				Capabilities: freshGrant.Enrollment.Capabilities,
				PushEnabled:  true,
				StateDir:     stateDir,
			})
			require.NoError(t, err)
			verifyBackupContainsIssue(t, res.BackupPath, spoke.Store.InstanceUID(), localPending.UID)

			// Spoke now matches restored hub; old local history was never published.
			_, err = spoke.Store.IssueByUID(ctx, kept.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = spoke.Store.IssueByUID(ctx, afterRestore.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = spoke.Store.IssueByUID(ctx, lost.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
			_, err = spoke.Store.IssueByUID(ctx, localPending.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
			_, err = root.Store.IssueByUID(ctx, localPending.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)

			// Project row & alias preserved.
			gotProj, err := spoke.Store.ProjectByUID(ctx, spoke.Project.UID)
			require.NoError(t, err)
			require.Equal(t, spoke.Project.ID, gotProj.ID)
			aliases, err := spoke.Store.ProjectAliases(ctx, spoke.Project.ID)
			require.NoError(t, err)
			require.Len(t, aliases, 1)
			require.Equal(t, alias.AliasIdentity, aliases[0].AliasIdentity)

			// Post-rejoin work syncs cleanly to the restored hub.
			spoke.Credential = config.FederationCredential{
				HubURL: root.HTTP.URL, HubProjectID: root.Project.ID, Token: freshGrant.Token,
				Actor: freshGrant.Enrollment.Actor, Capabilities: freshGrant.Enrollment.Capabilities,
			}
			postRejoin, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "After rejoin", Author: spoke.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)
			_, err = root.Store.IssueByUID(ctx, postRejoin.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestRejoinRelayAndDownstreamMachine(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			federationtest.SyncRelayMatrixNode(t, leaf)

			kept, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Root kept", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)
			backup := exportNodeBackupBytes(t, root.Store)

			// Create work after backup on root, relay, and leaf.
			lost, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Root lost", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)

			relayPending, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: relay.Project.ID, Title: "Relay unaccepted", Author: relay.Account,
			})
			require.NoError(t, err)
			leafPending, _, err := leaf.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: leaf.Project.ID, Title: "Leaf unaccepted", Author: leaf.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, leaf) // queued on relay for upstream

			// Restore root with revoked enrollments.
			restoreHubFromBackup(t, root, backend, backup, jsonl.ImportOptions{
				RequireEnrollmentChoice: true,
				RevokeActiveEnrollments: true,
			})
			afterRestore, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Root after restore", Author: root.Account,
			})
			require.NoError(t, err)

			// Relay hits 403 with withdrawn-access hint and stops serving downstream.
			relayBinding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, relay.Store, relayBinding, relay.Credential)
			require.ErrorContains(t, err, httpd.FederationAccessWithdrawnHint)
			relayBinding, err = relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.True(t, relayBinding.RelayConfig.UpstreamRevoked)

			// Relay preflight sees downstream enrollment + pending work.
			relayStateDir := filepath.Join(t.TempDir(), "relay-rejoin")
			preview, err := federation.InspectRejoin(ctx, relay.Store, relay.Project.Name, relayStateDir)
			require.NoError(t, err)
			require.True(t, preview.IsRelay)
			require.Equal(t, 1, preview.ActiveDownstreamEnrollments)
			require.NotEmpty(t, preview.KnownPendingChanges)

			// Rejoin relay first.
			newRelayGrant := enrollRelayGrant(t, root, relay, true)
			relayRes, err := federation.Rejoin(ctx, relay.Store, relay.Credentials, federation.RejoinOptions{
				ProjectName:     relay.Project.Name,
				HubURL:          root.HTTP.URL,
				HubProjectID:    root.Project.ID,
				Token:           newRelayGrant.Token,
				Actor:           newRelayGrant.Actor,
				LocalActor:      relay.Account,
				Capabilities:    newRelayGrant.Capabilities,
				PushEnabled:     true,
				ServeDownstream: true,
				StateDir:        relayStateDir,
			})
			require.NoError(t, err)
			require.True(t, relayRes.IsRelay)
			require.Equal(t, 1, relayRes.RevokedDownstream)
			verifyBackupContainsIssue(t, relayRes.BackupPath, relay.Store.InstanceUID(), relayPending.UID)
			verifyBackupContainsIssue(t, relayRes.BackupPath, relay.Store.InstanceUID(), leafPending.UID)

			// Old downstream token MUST be refused by the rejoined relay (even for older clients).
			assertOlderClientGetsWithdrawnHint(t, relay.HTTP.URL, relay.Project.ID, leaf.Credential.Token)

			// Root never received old relay/leaf pending history.
			_, err = root.Store.IssueByUID(ctx, relayPending.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
			_, err = root.Store.IssueByUID(ctx, leafPending.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)

			// Now enroll and rejoin leaf behind the rejoined relay.
			newLeafGrant := enrollRelayGrant(t, relay, leaf, false)
			leafStateDir := filepath.Join(t.TempDir(), "leaf-rejoin")
			leafRes, err := federation.Rejoin(ctx, leaf.Store, leaf.Credentials, federation.RejoinOptions{
				ProjectName:  leaf.Project.Name,
				HubURL:       relay.HTTP.URL,
				HubProjectID: relay.Project.ID,
				Token:        newLeafGrant.Token,
				Actor:        newLeafGrant.Actor,
				LocalActor:   leaf.Account,
				Capabilities: newLeafGrant.Capabilities,
				PushEnabled:  true,
				StateDir:     leafStateDir,
			})
			require.NoError(t, err)
			verifyBackupContainsIssue(t, leafRes.BackupPath, leaf.Store.InstanceUID(), leafPending.UID)

			// Leaf matches restored root.
			_, err = leaf.Store.IssueByUID(ctx, kept.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = leaf.Store.IssueByUID(ctx, afterRestore.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = leaf.Store.IssueByUID(ctx, lost.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
			_, err = leaf.Store.IssueByUID(ctx, leafPending.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)

			// End-to-end sync resumes: leaf -> relay -> root.
			relay.Credential = config.FederationCredential{
				HubURL: root.HTTP.URL, HubProjectID: root.Project.ID, Token: newRelayGrant.Token,
				Actor: newRelayGrant.Actor, Capabilities: newRelayGrant.Capabilities,
			}
			leaf.Credential = config.FederationCredential{
				HubURL: relay.HTTP.URL, HubProjectID: relay.Project.ID, Token: newLeafGrant.Token,
				Actor: newLeafGrant.Actor, Capabilities: newLeafGrant.Capabilities,
			}
			freshLeaf, _, err := leaf.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: leaf.Project.ID, Title: "Leaf after rejoin", Author: leaf.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, leaf)
			federationtest.SyncRelayMatrixNode(t, relay)
			_, err = root.Store.IssueByUID(ctx, freshLeaf.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestRejoinInterruptionAtEveryPhase(t *testing.T) {
	phases := []federation.RejoinPhase{
		federation.RejoinPhasePaused,
		federation.RejoinPhaseBackedUp,
		federation.RejoinPhasePrepared,
		federation.RejoinPhaseRevokedDownstream,
		federation.RejoinPhaseReplaced,
		federation.RejoinPhaseCompleted,
	}
	sentinel := errors.New("simulated crash")

	for _, backend := range []string{"sqlite", "postgres"} {
		for _, isRelay := range []bool{false, true} {
			mode := "direct"
			if isRelay {
				mode = "relay"
			}
			t.Run(backend+"/"+mode, func(t *testing.T) {
				for _, failPhase := range phases {
					t.Run(string(failPhase), func(t *testing.T) {
						ctx := t.Context()
						root := federationtest.NewRecoveryRoot(t, backend)
						node := federationtest.NewRelayMatrixNode(t, backend, "node-member")
						var leaf *federationtest.RelayMatrixNode
						if isRelay {
							federationtest.EnrollRelayMatrixReplica(t, root, node, "node-project", true)
							federationtest.SyncRelayMatrixNode(t, node)
							leaf = federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
							federationtest.EnrollRelayMatrixReplica(t, node, leaf, "leaf-project", false)
							federationtest.SyncRelayMatrixNode(t, leaf)
						} else {
							enrollDirectSpoke(t, root, node, "node-project")
						}

						kept, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{
							ProjectID: root.Project.ID, Title: "Kept", Author: root.Account,
						})
						require.NoError(t, err)
						federationtest.SyncRelayMatrixNode(t, node)
						backup := exportNodeBackupBytes(t, root.Store)

						localPending, _, err := node.Store.CreateIssue(ctx, db.CreateIssueParams{
							ProjectID: node.Project.ID, Title: "Pending local", Author: node.Account,
						})
						require.NoError(t, err)

						restoreHubFromBackup(t, root, backend, backup, jsonl.ImportOptions{
							RequireEnrollmentChoice: true,
							RevokeActiveEnrollments: true,
						})
						afterRestore, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{
							ProjectID: root.Project.ID, Title: "After restore", Author: root.Account,
						})
						require.NoError(t, err)

						var token, actor, caps string
						if isRelay {
							grant := enrollRelayGrant(t, root, node, true)
							token, actor, caps = grant.Token, grant.Actor, grant.Capabilities
						} else {
							grant, err := root.Store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
								SpokeInstanceUID: node.Store.InstanceUID(), ProjectID: &root.Project.ID,
								Capabilities: "pull,push", Actor: root.Account,
							})
							require.NoError(t, err)
							token, actor, caps = grant.Token, grant.Enrollment.Actor, grant.Enrollment.Capabilities
						}

						stateDir := filepath.Join(t.TempDir(), "state")
						opts := federation.RejoinOptions{
							ProjectName: node.Project.Name, HubURL: root.HTTP.URL, HubProjectID: root.Project.ID,
							Token: token, Actor: actor, LocalActor: node.Account, Capabilities: caps,
							PushEnabled: true, ServeDownstream: isRelay, StateDir: stateDir,
							OnBeforePhase: func(p federation.RejoinPhase) error {
								if p == failPhase {
									return sentinel
								}
								return nil
							},
						}

						_, err = federation.Rejoin(ctx, node.Store, node.Credentials, opts)
						require.ErrorIs(t, err, sentinel)

						// Old local history must NEVER be published halfway.
						_, err = root.Store.IssueByUID(ctx, localPending.UID, db.IncludeDeletedNo)
						require.ErrorIs(t, err, db.ErrNotFound)

						// Before PhaseReplaced, old project issues stay untouched.
						if failPhase != federation.RejoinPhaseCompleted {
							_, err = node.Store.IssueByUID(ctx, localPending.UID, db.IncludeDeletedNo)
							require.NoError(t, err)
						}

						// Before PhaseRevokedDownstream on a relay, downstream enrollment is still active.
						if isRelay && (failPhase == federation.RejoinPhasePaused || failPhase == federation.RejoinPhaseBackedUp || failPhase == federation.RejoinPhasePrepared || failPhase == federation.RejoinPhaseRevokedDownstream) {
							preview, err := federation.InspectRejoin(ctx, node.Store, node.Project.Name, stateDir)
							require.NoError(t, err)
							require.Equal(t, 1, preview.ActiveDownstreamEnrollments)
						}

						// If backup already completed, verify it is recorded and kept unchanged across retry.
						var priorBackupPath, priorBackupSHA string
						if failPhase == federation.RejoinPhasePrepared || failPhase == federation.RejoinPhaseRevokedDownstream || failPhase == federation.RejoinPhaseReplaced || failPhase == federation.RejoinPhaseCompleted {
							preview, err := federation.InspectRejoin(ctx, node.Store, node.Project.Name, stateDir)
							require.NoError(t, err)
							require.NotNil(t, preview.Resuming)
							require.True(t, preview.Resuming.BackupVerified)
							priorBackupPath = preview.Resuming.BackupPath
							priorBackupSHA = preview.Resuming.BackupSHA256
						}

						// Resume without failpoint and finish cleanly.
						opts.OnBeforePhase = nil
						res, err := federation.Rejoin(ctx, node.Store, node.Credentials, opts)
						require.NoError(t, err)
						if priorBackupPath != "" {
							require.Equal(t, priorBackupPath, res.BackupPath)
							require.Equal(t, priorBackupSHA, res.BackupSHA256)
						}
						verifyBackupContainsIssue(t, res.BackupPath, node.Store.InstanceUID(), localPending.UID)

						// Journal removed after completion.
						afterPreview, err := federation.InspectRejoin(ctx, node.Store, node.Project.Name, stateDir)
						require.NoError(t, err)
						require.Nil(t, afterPreview.Resuming)

						// Final state matches restored hub, zero old local history leaked.
						_, err = node.Store.IssueByUID(ctx, kept.UID, db.IncludeDeletedNo)
						require.NoError(t, err)
						_, err = node.Store.IssueByUID(ctx, afterRestore.UID, db.IncludeDeletedNo)
						require.NoError(t, err)
						_, err = node.Store.IssueByUID(ctx, localPending.UID, db.IncludeDeletedNo)
						require.ErrorIs(t, err, db.ErrNotFound)
						_, err = root.Store.IssueByUID(ctx, localPending.UID, db.IncludeDeletedNo)
						require.ErrorIs(t, err, db.ErrNotFound)
						if isRelay {
							assertOlderClientGetsWithdrawnHint(t, node.HTTP.URL, node.Project.ID, leaf.Credential.Token)
						}
					})
				}
			})
		}
	}
}
