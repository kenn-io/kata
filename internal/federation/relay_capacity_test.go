package federation_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json/v2"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
)

func TestRelayRecoveryUsesInstalledCheckpointAfterRootGrowth(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, scenario := range []string{"match", "interrupt", "two-resets-behind"} {
			t.Run(backend+"/"+scenario, func(t *testing.T) {
				ctx := t.Context()
				const capacity = 16384
				root := newRelayMatrixNodeFromStore(t, openRelayMatrixStore(t, backend, false, db.WithRelayCheckpointCapacity(capacity)), "root-member")
				project, err := root.store.CreateProject(ctx, "shared-project")
				require.NoError(t, err)
				root.project = project
				_, err = root.store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
				require.NoError(t, err)
				public := root.signer.PrivateKey.Public().(ed25519.PublicKey)
				require.NoError(t, root.store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
				relay := newRelayMatrixNode(t, backend, "relay-member")
				enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
				syncRelayMatrixNode(t, relay)
				binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				checkpoint, err := root.store.(db.RelayResetStore).CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
				require.NoError(t, err)
				checkpointKey := db.RelayResetMetadataPrefix + project.UID + "." + binding.RelayConfig.BindingUID
				prepared := relayRestoreMeta(t, root.store, checkpointKey)
				records := collectPreparedRelayBackupRecords(t, root.store)
				require.NoError(t, relay.store.(db.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation))
				acknowledged, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Acknowledged edit", Author: relay.account})
				require.NoError(t, err)
				syncRelayMatrixNode(t, relay)
				if scenario == "two-resets-behind" {
					binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
					require.NoError(t, err)
					later, err := root.store.(db.RelayResetStore).CreateRelayReset(db.WithRelayRequestedEpoch(ctx, binding.RelayConfig.ResetEpoch+1), binding.RelayConfig.BindingUID, root.signer)
					require.NoError(t, err)
					require.NoError(t, relay.store.(db.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, later.Manifest, later.Snapshot, later.Translation))
				}
				restored := openRelayMatrixStore(t, backend, false, db.WithRelayCheckpointCapacity(capacity))
				require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
				root.store = restored
				root.serve(t)
				{
					inner := *root.handler.Load()
					interrupted := false
					var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if scenario == "interrupt" && !interrupted && strings.HasSuffix(r.URL.Path, "/federation/relay") && r.Method == http.MethodGet && r.URL.Query().Get("epoch") == strconv.FormatInt(checkpoint.Translation.Authority.Epoch, 10) {
							interrupted = true
							http.Error(w, "interrupted before activation", http.StatusServiceUnavailable)
							return
						}
						inner.ServeHTTP(w, r)
					})
					root.handler.Store(&handler)
				}
				grown, _, err := restored.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Growth", Body: strings.Repeat("x", 20000), Author: root.account})
				require.NoError(t, err)
				queued, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Queued edit", Author: relay.account})
				require.NoError(t, err)
				binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				err = federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential)
				if scenario == "interrupt" {
					require.ErrorContains(t, err, "interrupted before activation")
					require.ErrorContains(t, err, "root hub lost 1 acknowledged relay edit; resending")
					grant, err := restored.AuthorizeFederationToken(ctx, relay.credential.Token, project.ID, "pull")
					require.NoError(t, err)
					require.Less(t, grant.RelayResetEpoch, checkpoint.Translation.Authority.Epoch)
				} else {
					require.ErrorContains(t, err, "root hub lost")
				}
				if scenario == "two-resets-behind" {
					grant, err := restored.AuthorizeFederationToken(ctx, relay.credential.Token, project.ID, "pull")
					require.NoError(t, err)
					require.Equal(t, checkpoint.Translation.Authority.Epoch, grant.RelayResetEpoch)
					binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
					require.NoError(t, err)
					err = federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential)
					require.ErrorContains(t, err, "relay_project_too_large")
					_, err = restored.IssueByUID(ctx, acknowledged.UID, db.IncludeDeletedNo)
					require.NoError(t, err)
					require.Equal(t, prepared, relayRestoreMeta(t, restored, checkpointKey), "intermediate recovery activates the retained checkpoint without rebuilding it")
					return
				}
				for range 3 {
					binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
					require.NoError(t, err)
					if err := federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential); err != nil {
						require.ErrorContains(t, err, "root hub lost")
					}
				}
				_, err = restored.IssueByUID(ctx, acknowledged.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				_, err = restored.IssueByUID(ctx, queued.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				_, err = relay.store.IssueByUID(ctx, grown.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, prepared, relayRestoreMeta(t, restored, checkpointKey), "recovery activates the retained checkpoint without rebuilding it")
			})
		}
	}
}

func relayMatrixRequest(t *testing.T, node *relayMatrixNode, method, path, token string, payload any) (int, []byte) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		body = bytes.NewReader(raw)
	}
	request, err := http.NewRequestWithContext(t.Context(), method, node.http.URL+path, body)
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := node.http.Client().Do(request)
	require.NoError(t, err)
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	return response.StatusCode, raw
}

// A root hub refuses to let a project grow past the point where its signed
// checkpoint could not be built, reports the measured size, and keeps smaller
// projects enrolling.
func TestRelayEnrollmentRefusesProjectOverCheckpointCapacity(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			const capacity = 8192
			root := newRelayMatrixNodeFromStore(t, openRelayMatrixStore(t, backend, false, db.WithRelayCheckpointCapacity(capacity)), "root-member")
			newRoot := func(name string) db.Project {
				project, err := root.store.CreateProject(ctx, name)
				require.NoError(t, err)
				_, err = root.store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
				require.NoError(t, err)
				return project
			}
			small := newRoot("small-project")
			large := newRoot("large-project")
			_, _, err := root.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: large.ID, Title: "Large body", Body: strings.Repeat("x", 3000), Author: "member"})
			require.NoError(t, err)
			_, _, err = root.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: small.ID, Title: "Small body", Author: "member"})
			require.NoError(t, err)

			enrollment := map[string]any{"project_id": large.ID, "spoke_instance_uid": "00000000000000000000000006", "capabilities": "claim,pull,push", "relay": api.RelayEnrollmentOptions{ProtocolVersion: 1}}
			status, raw := relayMatrixRequest(t, root, http.MethodPost, "/api/v1/federation/enrollments", root.userToken, enrollment)
			require.Equal(t, http.StatusConflict, status, string(raw))
			var envelope api.ErrorEnvelope
			require.NoError(t, json.Unmarshal(raw, &envelope))
			require.Equal(t, "relay_project_too_large", envelope.Error.Code)
			require.Contains(t, envelope.Error.Message, "the capacity is 8192 bytes")
			require.Contains(t, envelope.Error.Hint, "purge issues the project no longer needs")
			enrollments, err := root.store.ListFederationEnrollments(ctx)
			require.NoError(t, err)
			require.Empty(t, enrollments, "a refused enrollment issues no grant")

			leaf := newRelayMatrixNode(t, backend, "leaf-member")
			root.project = small
			enrollRelayMatrixReplica(t, root, leaf, "small-alias", false)
			syncRelayMatrixNode(t, leaf)
			issues, err := leaf.store.ListIssues(ctx, db.ListIssuesParams{ProjectID: leaf.project.ID})
			require.NoError(t, err)
			require.Len(t, issues, 1, "a project under capacity enrolls and syncs")

			status, raw = relayMatrixRequest(t, root, http.MethodGet, "/api/v1/federation/status", "bootstrap-test-token", nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var body api.FederationStatusBody
			require.NoError(t, json.Unmarshal(raw, &body))
			sizes := map[int64]api.FederationProjectStatus{}
			for _, s := range body.Statuses {
				sizes[s.ProjectID] = s
			}
			require.Zero(t, sizes[large.ID].RelayCheckpointCapacity, "a project without a live relay is not measured; the 409 already carried its size")
			require.Zero(t, sizes[large.ID].RelayCheckpointBytes)
			require.EqualValues(t, capacity, sizes[small.ID].RelayCheckpointCapacity)
			require.Positive(t, sizes[small.ID].RelayCheckpointBytes)
			require.LessOrEqual(t, sizes[small.ID].RelayCheckpointBytes, int64(capacity))
		})
	}
}
