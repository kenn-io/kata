package federation_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	kitvec "go.kenn.io/kit/vector"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/daemon/search"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/vector"
)

// R7: a root-selected connected relay may generate the preferred recipe using
// its existing local worker; the root remains a nonproducer and does not spend.
func TestEmbeddingSelectedRelayProducer(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, mode := range []string{"online", "enrollment_pending", "unreachable", "wrong_origin", "parent_revoked", "local_membership_revoked", "reconnect", "reconnect_with_artifact", "reconnect_unsynced_artifact", "stale_pending_artifact"} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				ctx := t.Context()
				root := newRelayMatrixNode(t, backend, "root-member", true)
				var connected atomic.Bool
				connected.Store(true)
				originalHandler := root.HTTP.Config.Handler
				proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !connected.Load() {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					originalHandler.ServeHTTP(w, r)
				}))
				t.Cleanup(proxy.Close)
				root.HTTP = proxy
				relay := newRelayMatrixNode(t, backend, "relay-member", true)
				project, err := root.Store.CreateProject(ctx, "selected-relay-producer")
				require.NoError(t, err)
				root.Project = project
				_, err = root.Store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
				require.NoError(t, err)
				public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
				require.NoError(t, root.Store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
				var requests atomic.Int32
				provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					var input struct {
						Input []string `json:"input"`
					}
					require.NoError(t, json.UnmarshalRead(r.Body, &input))
					require.Len(t, input.Input, 2)
					require.NoError(t, json.MarshalWrite(w, map[string]any{"data": []map[string]any{{"index": 0, "embedding": []float32{1, 0}}, {"index": 1, "embedding": []float32{0, 1}}}}))
				}))
				t.Cleanup(provider.Close)
				client, err := embedding.New(embedding.Config{BaseURL: provider.URL, Model: "example-model", Dims: 2})
				require.NoError(t, err)
				recipe, err := client.ArtifactIdentity("", "", "")
				require.NoError(t, err)
				producer := db.ProjectEmbeddingProducer{ProducerInstanceUID: relay.Store.InstanceUID(), Recipe: recipe}
				raw, err := json.Marshal(producer)
				require.NoError(t, err)
				_, err = root.Store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{ProjectID: project.ID, Actor: "owner", Patch: map[string]jsontext.Value{db.ProjectEmbeddingMetadataKey: raw}})
				require.NoError(t, err)
				enrollRelayMatrixReplica(t, root, relay, "relay-producer-alias", true)
				issue, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: project.ID, Title: "Relay generated chunks", Body: strings.Repeat("界", 2100), Author: "assistant"})
				require.NoError(t, err)
				syncRelayMatrixNode(t, relay)
				current, err := relay.Store.ProjectByID(ctx, relay.Project.ID)
				require.NoError(t, err)
				selected, err := db.ProjectEmbeddingProducerFromMetadata(current.Metadata)
				require.NoError(t, err)
				require.NotNil(t, selected)
				require.Equal(t, producer, *selected)
				pendingOffer := mode == "reconnect_unsynced_artifact" || mode == "stale_pending_artifact"
				if mode == "reconnect_with_artifact" || pendingOffer {
					identity, err := client.ArtifactIdentity(project.UID, issue.UID, root.Store.InstanceUID())
					require.NoError(t, err)
					artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{1, 0}, {0, 1}})
					require.NoError(t, err)
					durable, err := root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artifact)
					require.NoError(t, err)
					require.True(t, durable)
				}

				var canaryRequests atomic.Int32
				canary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					canaryRequests.Add(1)
					w.WriteHeader(http.StatusForbidden)
				}))
				t.Cleanup(canary.Close)
				if mode == "unreachable" || mode == "reconnect" || mode == "reconnect_with_artifact" || pendingOffer {
					connected.Store(false)
				}
				if mode == "wrong_origin" {
					misrouted := relay.Credential
					misrouted.HubURL = canary.URL
					require.NoError(t, relay.Credentials.StoreFederationCredential(ctx, relay.Project.UID, misrouted))
				}
				if mode == "enrollment_pending" {
					pending := relay.Credential
					pending.RelayEnrollmentPending = true
					require.NoError(t, relay.Credentials.StoreFederationCredential(ctx, relay.Project.UID, pending))
				}
				if mode == "parent_revoked" {
					parent, err := root.Store.ResolveAPIToken(ctx, root.UserToken)
					require.NoError(t, err)
					_, _, err = root.Store.RevokeAPIToken(ctx, parent.ID, "owner")
					require.NoError(t, err)
				}
				if mode == "local_membership_revoked" {
					team, _, err := relay.Store.CreateTeam(ctx, "producer-allowed-team", "owner")
					require.NoError(t, err)
					_, err = relay.Store.SetTeamMembership(ctx, team.UID, relay.Account, true, "owner")
					require.NoError(t, err)
					policy, err := relay.Store.ProjectAccessPolicy(ctx, relay.Project.UID)
					require.NoError(t, err)
					policy.Visibility = "teams"
					policy.TeamUIDs = []string{team.UID}
					_, _, err = relay.Store.SetProjectAccessPolicy(ctx, policy, "owner")
					require.NoError(t, err)
					_, err = relay.Store.SetTeamMembership(ctx, team.UID, relay.Account, false, "owner")
					require.NoError(t, err)
				}

				for _, node := range []*relayMatrixNode{root, relay} {
					var ix *vector.Index
					if pg, ok := node.Store.(*pgstore.Store); ok {
						ix, err = vector.OpenPostgres(ctx, pg.DB)
					} else {
						ix, err = vector.Open(ctx, filepath.Join(t.TempDir(), "vectors.db"))
					}
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, ix.Close()) })
					worker := search.NewReconciler(node.Store, ix, client, search.ReconcilerConfig{SweepEvery: time.Hour, FederationProducerAllowed: func(ctx context.Context, uid string, recipe embedding.ArtifactIdentity, _ activity.Admission, syncArtifacts bool) (bool, error) {
						if !syncArtifacts {
							return federation.EmbeddingProducerAuthorized(ctx, node.Store, node.Credentials, uid, recipe)
						}
						return federation.EmbeddingProducerConnected(ctx, node.Store, node.Credentials, uid, recipe)
					}})
					runCtx, cancel := context.WithCancel(ctx)
					done := make(chan error, 1)
					go func() { done <- worker.Run(runCtx) }()
					//nolint:kennlint // sleeptest: Native database and HTTP worker progress requires real I/O; bounded polling observes retained state.
					require.Eventually(t, func() bool { return worker.Health().LastSuccessAt != nil }, 10*time.Second, 10*time.Millisecond)
					cancel()
					select {
					case err := <-done:
						require.ErrorIs(t, err, context.Canceled)
					case <-time.After(10 * time.Second):
						t.Fatal("producer worker did not stop")
					}
					if node == root {
						require.Zero(t, requests.Load())
					} else if mode == "online" {
						require.EqualValues(t, 1, requests.Load(), "selected connected relay uses one local worker request")
					} else {
						require.Zero(t, requests.Load(), "selected relay requires current authorized upstream access")
						require.EqualValues(t, 1, worker.Health().Backlog)
						if mode == "wrong_origin" {
							failure := worker.Health().ProducerErrors[relay.Project.UID]
							require.Contains(t, failure.Message, "credential hub origin does not match", "a misrouted credential is reported, not shown as waiting")
							require.NotContains(t, failure.Message, canary.URL)
						}
						if mode == "reconnect" || mode == "reconnect_with_artifact" || pendingOffer {
							connected.Store(true)
							if !pendingOffer {
								syncRelayMatrixNode(t, relay)
							}
							runReplay := func() *search.Reconciler {
								replay := search.NewReconciler(node.Store, ix, client, search.ReconcilerConfig{SweepEvery: time.Hour, FederationProducerAllowed: func(ctx context.Context, uid string, recipe embedding.ArtifactIdentity, _ activity.Admission, syncArtifacts bool) (bool, error) {
									if !syncArtifacts {
										return federation.EmbeddingProducerAuthorized(ctx, node.Store, node.Credentials, uid, recipe)
									}
									return federation.EmbeddingProducerConnected(ctx, node.Store, node.Credentials, uid, recipe)
								}})
								replayCtx, stop := context.WithCancel(ctx)
								t.Cleanup(stop)
								finished := make(chan error, 1)
								go func() { finished <- replay.Run(replayCtx) }()
								//nolint:kennlint // sleeptest: Native database and HTTP worker progress requires real I/O; bounded polling observes retained state.
								require.Eventually(t, func() bool { return replay.Health().LastSuccessAt != nil }, 10*time.Second, 10*time.Millisecond)
								stop()
								select {
								case err := <-finished:
									require.ErrorIs(t, err, context.Canceled)
								case <-time.After(10 * time.Second):
									t.Fatal("reconnected producer worker did not stop")
								}
								return replay
							}
							replay := runReplay()
							if pendingOffer {
								// Eligibility is a bounded probe: it never pulls the hub's
								// pending artifact itself. The worker waits for the
								// federation runner instead of paying for a duplicate.
								require.Zero(t, requests.Load(), "a pending upstream artifact defers paid fill without an eligibility-side sync")
								require.EqualValues(t, 1, replay.Health().Backlog)
								require.Contains(t, replay.Health().ProducerErrors[relay.Project.UID].Message, "waiting for federation sync")
								_, err := relay.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
								require.NoError(t, err)
								hits, err := ix.Query(db.WithAuthorizedProjects(ctx, []string{project.UID}), client.Generation().Fingerprint(), kitvec.Vector{0, 1}, 1)
								require.NoError(t, err)
								require.Empty(t, hits, "the artifact arrives through the runner's sync, not the eligibility check")
								if mode == "stale_pending_artifact" {
									// An offer the hub cannot deliver would otherwise defer
									// local fill forever. Past the wait, fill proceeds locally.
									t.Cleanup(federation.SetEmbeddingProducerClockForTest(func() time.Time {
										return time.Now().Add(federation.EmbeddingProducerPendingArtifactWait + time.Second)
									}))
									replay = runReplay()
									require.EqualValues(t, 1, requests.Load(), "a pending offer older than the wait no longer defers local fill")
									require.Zero(t, replay.Health().Backlog)
									require.NotContains(t, replay.Health().ProducerErrors, relay.Project.UID)
									return
								}
								syncRelayMatrixNode(t, relay)
								replay = runReplay()
							}
							if mode == "reconnect_with_artifact" || pendingOffer {
								require.Zero(t, requests.Load(), "synced compatible artifacts are reused before paid fill even at the designated relay")
								require.Zero(t, replay.Health().Backlog, "synced artifacts must enter the index before fill finishes")
								hits, err := ix.Query(db.WithAuthorizedProjects(ctx, []string{project.UID}), client.Generation().Fingerprint(), kitvec.Vector{0, 1}, 1)
								require.NoError(t, err)
								require.Len(t, hits, 1)
								require.Equal(t, issue.UID, hits[0].Doc)
								require.Equal(t, 1, hits[0].ChunkIndex)
							} else {
								require.EqualValues(t, 1, requests.Load(), "reconnection resumes the same designated local worker")
							}
						}
					}
					require.Zero(t, canaryRequests.Load(), "enrollment credentials stay on their configured origin")
				}
			})
		}
	}
}
