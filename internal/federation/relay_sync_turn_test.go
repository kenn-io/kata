package federation_test

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/federation"
)

func TestRelayPullBoundaryPrecedesConcurrentEvent(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			var armed atomic.Bool
			created := make(chan struct {
				issue db.Issue
				at    time.Time
				err   error
			}, 1)
			handler := root.http.Config.Handler
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Query().Get("stream") == db.RelayStreamReceipt && armed.Swap(false) {
					issue, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Arrived during pull", Author: root.account})
					at := time.Now().UTC().Truncate(time.Millisecond)
					if err == nil {
						err = relay.store.RecordFederationSyncError(ctx, relay.project.ID, errors.New("temporary failure"), at)
					}
					created <- struct {
						issue db.Issue
						at    time.Time
						err   error
					}{issue, at, err}
					// The timestamps are stored to milliseconds; separate the event
					// and completed request so the test can compare their order.
					timer := time.NewTimer(25 * time.Millisecond) //nolint:kennlint // deadlinetest: persisted timestamps need distinct wall-clock milliseconds across real HTTP.
					defer timer.Stop()
					select {
					case <-timer.C:
					case <-ctx.Done():
						return
					}
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)
			root.http = proxy
			enrollRelayMatrixReplica(t, root, relay, "concurrent-alias", false)
			syncRelayMatrixNode(t, relay)
			runner := &federation.Runner{DB: relay.store, Credentials: relay.credentials}
			armed.Store(true)
			require.NoError(t, runner.RunOnce(ctx))
			require.False(t, armed.Load())
			result := <-created
			require.NoError(t, result.err)
			_, err := relay.store.IssueByUID(ctx, result.issue.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
			status, err := relay.store.FederationSyncStatusByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.NotNil(t, status.LastRelayPullSuccessAt)
			require.False(t, status.LastRelayPullSuccessAt.After(result.at), "the reported boundary cannot pass an event left upstream")
			require.NotNil(t, status.LastPullSuccessAt)
			require.True(t, status.LastPullSuccessAt.After(result.at), "bridge freshness counts the completed operation")
			// The runner clears errors after success; restore the earlier one to
			// exercise the bridge's comparison against the completed operation.
			require.NoError(t, relay.store.RecordFederationSyncError(ctx, relay.project.ID, errors.New("temporary failure"), result.at))
			code, raw := relayMatrixRequest(t, relay, http.MethodGet, "/api/v1/federation/bridges/"+relay.project.Name, "bootstrap-test-token", nil)
			require.Equal(t, http.StatusOK, code, string(raw))
			var bridge api.FederationBridgeStatusBody
			require.NoError(t, json.Unmarshal(raw, &bridge))
			require.Equal(t, "connected", bridge.State)
			require.NoError(t, runner.RunOnce(ctx))
			_, err = relay.store.IssueByUID(ctx, result.issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestRelayPartialArtifactKeepsPullTime(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			var armed atomic.Bool
			created := make(chan struct {
				artifact embedding.EmbeddingArtifact
				err      error
			}, 1)
			handler := root.http.Config.Handler
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Query().Get("stream") == db.RelayStreamArtifact && armed.Swap(false) {
					var laterArtifact embedding.EmbeddingArtifact
					var createErr error
					var later db.Issue
					later, _, createErr = root.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: root.project.ID, Title: "Later artifact", Author: root.account})
					if createErr == nil {
						laterArtifact, createErr = relayBackupArtifact(root, later, "example-model")
						if createErr == nil {
							_, createErr = root.store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, laterArtifact)
						}
					}
					created <- struct {
						artifact embedding.EmbeddingArtifact
						err      error
					}{laterArtifact, createErr}
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)
			root.http = proxy
			enrollRelayMatrixReplica(t, root, relay, "artifact-alias", false)
			issue, _, err := root.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: root.project.ID, Title: "Artifact", Author: root.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			artifact, err := relayBackupArtifact(root, issue, "example-model")
			require.NoError(t, err)
			_, err = root.store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artifact)
			require.NoError(t, err)
			before, err := relay.store.FederationSyncStatusByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			var results []error
			runner := &federation.Runner{DB: relay.store, Credentials: relay.credentials, OnSpokeResult: func(_ int64, err error) { results = append(results, err) }}
			armed.Store(true)
			require.NoError(t, runner.RunOnce(ctx))
			require.False(t, armed.Load())
			result := <-created
			require.NoError(t, result.err)
			after, err := relay.store.FederationSyncStatusByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.Equal(t, before.LastRelayPullSuccessAt, after.LastRelayPullSuccessAt)
			require.Equal(t, []error{nil}, results, "a short artifact prefix alone does not request another turn")
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			pending, err := root.store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamArtifact, 32)
			require.NoError(t, err)
			require.Len(t, pending, 1, "the first artifact was accepted while the later issue is missing")
			_, err = relay.store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.project.UID, artifact.Digest)
			require.NoError(t, err)
			require.NoError(t, runner.RunOnce(ctx))
			after, err = relay.store.FederationSyncStatusByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			_, err = relay.store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.project.UID, result.artifact.Digest)
			require.NoError(t, err)
			require.True(t, after.LastRelayPullSuccessAt.After(*before.LastRelayPullSuccessAt))
		})
	}
}

func TestRelayResetDrainKeepsPullTime(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			_, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Checkpoint issue", Author: root.account})
			require.NoError(t, err)
			enrollRelayMatrixReplica(t, root, relay, "reset-alias", false)
			syncRelayMatrixNode(t, relay)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			creator := root.store.(interface {
				CreateRelayReset(context.Context, string, db.RootAttributionSigner) (db.RelayResetCheckpoint, error)
			})
			_, err = creator.CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
			require.NoError(t, err)
			executor := root.store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			query := "DELETE FROM events WHERE project_id=?"
			if backend == "postgres" {
				query = "DELETE FROM events WHERE project_id=$1"
			}
			_, err = executor.ExecContext(ctx, query, root.project.ID)
			require.NoError(t, err)
			for i := range 5 {
				_, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: fmt.Sprintf("Reset backlog %d", i), Author: relay.account})
				require.NoError(t, err)
			}
			before, err := relay.store.FederationSyncStatusByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.NotNil(t, before.LastRelayPullSuccessAt)
			t.Cleanup(federation.SetRelaySyncTurnBudgetForTest(1, 2))
			runner := &federation.Runner{DB: relay.store, Credentials: relay.credentials}
			require.NoError(t, runner.RunOnce(ctx))
			after, err := relay.store.FederationSyncStatusByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.Equal(t, before.LastRelayPullSuccessAt, after.LastRelayPullSuccessAt)
			current, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.Equal(t, binding.RelayConfig.ResetEpoch, current.RelayConfig.ResetEpoch, "reset waits for the outbound backlog")
			for range 10 {
				require.NoError(t, runner.RunOnce(ctx))
				current, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				after, err = relay.store.FederationSyncStatusByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				if current.RelayConfig.ResetEpoch > binding.RelayConfig.ResetEpoch && after.LastRelayPullSuccessAt != nil && after.LastRelayPullSuccessAt.After(*before.LastRelayPullSuccessAt) {
					break
				}
			}
			require.Greater(t, current.RelayConfig.ResetEpoch, binding.RelayConfig.ResetEpoch)
			require.NotNil(t, after.LastRelayPullSuccessAt)
			require.True(t, after.LastRelayPullSuccessAt.After(*before.LastRelayPullSuccessAt))
		})
	}
}

func TestRelayPartialPullSurvivesReopen(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			var open func() (db.Storage, error)
			if backend == "sqlite" {
				path := filepath.Join(t.TempDir(), "relay.db")
				open = func() (db.Storage, error) { return sqlitestore.Open(ctx, path) }
			} else {
				dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
				t.Cleanup(cleanup)
				open = func() (db.Storage, error) { return pgstore.Open(ctx, dsn) }
			}
			store, err := open()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNodeFromStore(t, store, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "reopen-alias", false)
			syncRelayMatrixNode(t, relay)
			before, err := store.FederationSyncStatusByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.NotNil(t, before.LastRelayPullSuccessAt)
			readStatus := func() api.FederationProjectStatus {
				code, raw := relayMatrixRequest(t, relay, http.MethodGet, "/api/v1/federation/status", "bootstrap-test-token", nil)
				require.Equal(t, http.StatusOK, code, string(raw))
				var body api.FederationStatusBody
				require.NoError(t, json.Unmarshal(raw, &body))
				require.Len(t, body.Statuses, 1)
				return body.Statuses[0]
			}
			require.Equal(t, before.LastRelayPullSuccessAt, readStatus().LastSuccessfulSyncAt)
			for i := range 5 {
				_, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: fmt.Sprintf("Waiting issue %d", i), Author: root.account})
				require.NoError(t, err)
			}
			localIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Local edit", Author: relay.account})
			require.NoError(t, err)
			t.Cleanup(federation.SetRelaySyncTurnBudgetForTest(2, 1))
			var results []error
			runner := &federation.Runner{DB: store, Credentials: relay.credentials, OnSpokeResult: func(_ int64, err error) { results = append(results, err) }}
			require.NoError(t, runner.RunOnce(ctx))
			require.Empty(t, results, "the partial pull requests another turn")
			_, err = root.store.IssueByUID(ctx, localIssue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			partial := readStatus()
			require.Equal(t, before.LastRelayPullSuccessAt, partial.LastSuccessfulSyncAt)
			require.NotNil(t, partial.LastPushSuccessAt)
			require.NoError(t, store.Close())
			store, err = open()
			require.NoError(t, err)
			relay.store = store
			relay.serve(t)
			runner.DB = store
			after, err := store.FederationSyncStatusByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.Equal(t, before.LastRelayPullSuccessAt, after.LastRelayPullSuccessAt)
			require.Equal(t, before.LastRelayPullSuccessAt, readStatus().LastSuccessfulSyncAt)
			for range 3 {
				require.NoError(t, runner.RunOnce(ctx))
			}
			completed := readStatus()
			require.NotNil(t, completed.LastSuccessfulSyncAt)
			require.True(t, completed.LastSuccessfulSyncAt.After(*before.LastRelayPullSuccessAt))
		})
	}
}

func TestRelayOutboundArtifactsDoNotHoldPullTime(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "outbound-alias", false)
			issue, _, err := root.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: root.project.ID, Title: "Artifact source", Author: root.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			for i := range 33 {
				artifact, err := relayBackupArtifact(relay, issue, fmt.Sprintf("example-model-%d", i))
				require.NoError(t, err)
				_, err = relay.store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artifact)
				require.NoError(t, err)
			}
			before, err := relay.store.FederationSyncStatusByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			t.Cleanup(federation.SetRelaySyncTurnBudgetForTest(1, 2))
			var results []error
			runner := &federation.Runner{DB: relay.store, Credentials: relay.credentials, OnSpokeResult: func(_ int64, err error) { results = append(results, err) }}
			require.NoError(t, runner.RunOnce(ctx))
			after, err := relay.store.FederationSyncStatusByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.True(t, after.LastRelayPullSuccessAt.After(*before.LastRelayPullSuccessAt))
			require.Empty(t, results, "the outbound budget requests another turn")
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			pending, err := relay.store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamArtifact, 32)
			require.NoError(t, err)
			require.NotEmpty(t, pending)
		})
	}
}

// Partial relay turns defer outcome reports, and the runner resumes catch-up
// without waiting for its interval.
func TestRunnerDefersRelayOutcomesUntilCatchUpCompletes(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRelayMatrixNode(t, backend, "root-member")
			relay := newRelayMatrixNode(t, backend, "relay-member")
			project, err := root.store.CreateProject(ctx, "budgeted-project")
			require.NoError(t, err)
			root.project = project
			_, err = root.store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			public := root.signer.PrivateKey.Public().(ed25519.PublicKey)
			require.NoError(t, root.store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
			enrollRelayMatrixReplica(t, root, relay, "budgeted-alias", false)
			syncRelayMatrixNode(t, relay)
			t.Cleanup(federation.SetRelaySyncTurnBudgetForTest(1, 2))

			for i := range 5 {
				_, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("Backlog issue %d", i), Author: "assistant"})
				require.NoError(t, err)
			}
			mirrored := func() int {
				issues, err := relay.store.ListIssues(ctx, db.ListIssuesParams{ProjectID: relay.project.ID})
				require.NoError(t, err)
				return len(issues)
			}
			// Recovery waits until the empty fourth batch proves the stream drained;
			// the first three turns leave the outcome observer untouched.
			var results []error
			outcomeRunner := &federation.Runner{DB: relay.store, Credentials: relay.credentials, OnSpokeResult: func(id int64, err error) {
				require.Equal(t, relay.project.ID, id)
				results = append(results, err)
			}}
			for turn, want := range []int{2, 4, 5, 5} {
				require.NoError(t, outcomeRunner.RunOnce(ctx))
				require.Equal(t, want, mirrored(), "turn %d applies one budgeted batch", turn+1)
				if turn < 3 {
					require.Empty(t, results, "partial turns preserve outage state")
				}
			}
			require.Equal(t, []error{nil}, results, "only a full pass reports recovery")

			for i := range 5 {
				_, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("Second backlog issue %d", i), Author: "assistant"})
				require.NoError(t, err)
			}
			runner := &federation.Runner{DB: relay.store, Credentials: relay.credentials, Interval: time.Hour}
			runCtx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- runner.Run(runCtx) }()
			//nolint:kennlint // sleeptest: The runner drives real HTTP relay hops; bounded polling observes the mirrored projection.
			require.Eventually(t, func() bool { return mirrored() == 10 }, 20*time.Second, 20*time.Millisecond, "the runner reschedules budgeted turns instead of waiting an hour")
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
		})
	}
}

// A budgeted turn reschedules only the spokes that stopped with work
// remaining. Another hub this daemon follows is polled once per pass, not once
// per catch-up turn of an unrelated backlog.
func TestRunnerRepollsOnlySpokesWithRemainingWork(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			busy := newRelayMatrixNode(t, backend, "busy-member")
			idle := newRelayMatrixNode(t, backend, "idle-member")
			var idleMetadata atomic.Int32
			idleHandler := idle.http.Config.Handler
			idleProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/federation/metadata") {
					idleMetadata.Add(1)
				}
				idleHandler.ServeHTTP(w, r)
			}))
			t.Cleanup(idleProxy.Close)
			idle.http = idleProxy
			relay := newRelayMatrixNode(t, backend, "relay-member")
			for _, root := range []*relayMatrixNode{busy, idle} {
				project, err := root.store.CreateProject(ctx, root.account+"-project")
				require.NoError(t, err)
				root.project = project
				_, err = root.store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
				require.NoError(t, err)
				public := root.signer.PrivateKey.Public().(ed25519.PublicKey)
				require.NoError(t, root.store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
				enrollRelayMatrixReplica(t, root, relay, root.account+"-alias", false)
			}
			busyReplica, err := relay.store.ProjectByUID(ctx, busy.project.UID)
			require.NoError(t, err)
			t.Cleanup(federation.SetRelaySyncTurnBudgetForTest(1, 2))
			for i := range 7 {
				_, _, err := busy.store.CreateIssue(db.WithRootAttribution(ctx, busy.signer, busy.account), db.CreateIssueParams{ProjectID: busy.project.ID, Title: fmt.Sprintf("Busy backlog %d", i), Author: "assistant"})
				require.NoError(t, err)
			}
			runner := &federation.Runner{DB: relay.store, Credentials: relay.credentials, Interval: time.Hour}
			runCtx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- runner.Run(runCtx) }()
			mirrored := func() int {
				issues, err := relay.store.ListIssues(ctx, db.ListIssuesParams{ProjectID: busyReplica.ID})
				require.NoError(t, err)
				return len(issues)
			}
			//nolint:kennlint // sleeptest: The runner drives real HTTP relay hops; bounded polling observes the mirrored projection.
			require.Eventually(t, func() bool { return mirrored() == 7 }, 20*time.Second, 20*time.Millisecond)
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
			require.EqualValues(t, 1, idleMetadata.Load(), "the idle hub is polled once per pass while the busy spoke catches up")
		})
	}
}

// Restored upstream access is recorded by the first turn; later turns of the
// same on-demand sync must continue from the stored binding rather than retry
// the recovery with the configuration that was already replaced.
func TestOnDemandSyncRecoversRevokedUpstreamAcrossTurns(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "recovering-alias", true)
			syncRelayMatrixNode(t, relay)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			revoked := *binding.RelayConfig
			revoked.UpstreamRevoked = true
			binding, err = relay.store.SetRelayBindingConfig(ctx, relay.project.ID, revoked)
			require.NoError(t, err)
			t.Cleanup(federation.SetRelaySyncTurnBudgetForTest(1, 2))
			for i := range 5 {
				_, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: fmt.Sprintf("Backlog after regrant %d", i), Author: "assistant"})
				require.NoError(t, err)
			}
			require.NoError(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), "turn two must not retry the recovery with the stale revoked config")
			current, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.False(t, current.RelayConfig.UpstreamRevoked)
			issues, err := relay.store.ListIssues(ctx, db.ListIssuesParams{ProjectID: relay.project.ID})
			require.NoError(t, err)
			require.Len(t, issues, 5, "the on-demand sync drains the whole backlog")
		})
	}
}

// Only a successful turn that used its budget runs again immediately. A turn
// that fails waits for the normal interval like a drained project does.
func TestRunnerLeavesFailedTurnsOnTheInterval(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			var metadata atomic.Int32
			rootHandler := root.http.Config.Handler
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/federation/metadata") && metadata.Add(1) > 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				rootHandler.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)
			root.http = proxy
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "failing-alias", false)
			t.Cleanup(federation.SetRelaySyncTurnBudgetForTest(1, 2))
			for i := range 5 {
				_, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: fmt.Sprintf("Backlog before outage %d", i), Author: "assistant"})
				require.NoError(t, err)
			}
			failed := make(chan error, 1)
			wake := federation.NewWakeQueue()
			runner := &federation.Runner{DB: relay.store, Credentials: relay.credentials, Interval: time.Hour, Wake: wake, OnError: func(err error) {
				select {
				case failed <- err:
				default:
				}
			}}
			debouncing := observeRunnerDebounce(runner)
			runCtx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- runner.Run(runCtx) }()
			mirrored := func() int {
				issues, err := relay.store.ListIssues(ctx, db.ListIssuesParams{ProjectID: relay.project.ID})
				require.NoError(t, err)
				return len(issues)
			}
			select {
			case err := <-failed:
				require.ErrorContains(t, err, "503")
			case <-time.After(20 * time.Second):
				t.Fatal("the second turn did not report the outage")
			}
			requireRunnerWaitsForInterval(t, wake, debouncing)
			require.EqualValues(t, 2, metadata.Load(), "the failed second turn is not retried until the interval")
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
			require.Equal(t, 2, mirrored(), "the first budgeted turn applied one batch before the outage")
		})
	}
}

// With the daemon's own wiring, pulled events are broadcast to clients and
// hooks but do not wake the runner, so a catch-up on one project still polls
// an unrelated hub once per pass.
func TestRunnerCatchUpIgnoresWakesFromItsOwnPulls(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			busy := newRelayMatrixNode(t, backend, "busy-member")
			idle := newRelayMatrixNode(t, backend, "idle-member")
			var idleMetadata atomic.Int32
			idleHandler := idle.http.Config.Handler
			idleProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/federation/metadata") {
					idleMetadata.Add(1)
				}
				idleHandler.ServeHTTP(w, r)
			}))
			t.Cleanup(idleProxy.Close)
			idle.http = idleProxy
			relay := newRelayMatrixNode(t, backend, "relay-member")
			for _, root := range []*relayMatrixNode{busy, idle} {
				project, err := root.store.CreateProject(ctx, root.account+"-project")
				require.NoError(t, err)
				root.project = project
				_, err = root.store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
				require.NoError(t, err)
				public := root.signer.PrivateKey.Public().(ed25519.PublicKey)
				require.NoError(t, root.store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
				enrollRelayMatrixReplica(t, root, relay, root.account+"-alias", false)
			}
			busyReplica, err := relay.store.ProjectByUID(ctx, busy.project.UID)
			require.NoError(t, err)
			t.Cleanup(federation.SetRelaySyncTurnBudgetForTest(1, 2))
			for i := range 7 {
				_, _, err := busy.store.CreateIssue(db.WithRootAttribution(ctx, busy.signer, busy.account), db.CreateIssueParams{ProjectID: busy.project.ID, Title: fmt.Sprintf("Busy backlog %d", i), Author: "assistant"})
				require.NoError(t, err)
			}
			broadcaster := daemon.NewEventBroadcaster()
			publisher := daemon.NewEventPublisher(broadcaster, nil)
			var published atomic.Int32
			clients := broadcaster.Subscribe(daemon.SubFilter{})
			t.Cleanup(clients.Unsub)
			go func() {
				for range clients.Ch {
					published.Add(1)
				}
			}()
			wake := federation.NewWakeQueue()
			runCtx, cancel := context.WithCancel(ctx)
			go daemon.SubscribeFederationWakes(broadcaster, relay.store, wake.WakeProject, wake.WakeAll)(runCtx)
			runner := &federation.Runner{DB: relay.store, Credentials: relay.credentials, Interval: time.Hour, Wake: wake, OnPulledEventsFrom: func(projectID int64, events []db.Event, fork activity.Admission) {
				publisher.EventsFrom(projectID, events, fork)
			}}
			done := make(chan error, 1)
			go func() { done <- runner.Run(runCtx) }()
			mirrored := func() int {
				issues, err := relay.store.ListIssues(ctx, db.ListIssuesParams{ProjectID: busyReplica.ID})
				require.NoError(t, err)
				return len(issues)
			}
			//nolint:kennlint // sleeptest: The runner drives real HTTP relay hops; bounded polling observes the mirrored projection.
			require.Eventually(t, func() bool { return mirrored() == 7 && published.Load() >= 7 }, 20*time.Second, 20*time.Millisecond)
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
			require.EqualValues(t, 1, idleMetadata.Load(), "pulled events reach clients but do not restart the pass over idle hubs")
		})
	}
}

// A spoke whose claim retry fails while its relay sync turn uses up the
// budget reports the failure and waits for the interval, even though the turn
// itself left deliveries pending.
func TestRunnerLeavesSpokesWithFailedClaimRetriesOnTheInterval(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			var metadata atomic.Int32
			rootHandler := root.http.Config.Handler
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// A 502 fails the claim without asking the spoke to
				// wait, so the sync turn still runs.
				if strings.Contains(r.URL.Path, "acquire") {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				if strings.HasSuffix(r.URL.Path, "/federation/metadata") {
					metadata.Add(1)
				}
				rootHandler.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)
			root.http = proxy
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "claiming-alias", false)
			syncRelayMatrixNode(t, relay)
			issues, err := relay.store.ListIssues(ctx, db.ListIssuesParams{ProjectID: relay.project.ID})
			require.NoError(t, err)
			require.Empty(t, issues)
			seed, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Claimed issue", Author: "assistant"})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			_, err = relay.store.EnqueuePendingClaim(ctx, db.PendingClaimParams{ProjectID: relay.project.ID, IssueRef: seed.UID, Principal: db.ClaimPrincipal{HolderInstanceUID: relay.store.InstanceUID(), Holder: "relay-member", ClientKind: "cli"}, ClaimKind: "hard", Now: time.Now().UTC()})
			require.NoError(t, err)
			t.Cleanup(federation.SetRelaySyncTurnBudgetForTest(1, 2))
			for i := range 5 {
				_, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: fmt.Sprintf("Backlog behind a failing claim %d", i), Author: "assistant"})
				require.NoError(t, err)
			}
			metadata.Store(0)
			failed := make(chan error, 1)
			wake := federation.NewWakeQueue()
			runner := &federation.Runner{DB: relay.store, Credentials: relay.credentials, Interval: time.Hour, Wake: wake, OnError: func(err error) {
				select {
				case failed <- err:
				default:
				}
			}}
			debouncing := observeRunnerDebounce(runner)
			runCtx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- runner.Run(runCtx) }()
			select {
			case err := <-failed:
				require.ErrorContains(t, err, "502")
			case <-time.After(20 * time.Second):
				t.Fatal("the failed claim retry was not reported")
			}
			requireRunnerWaitsForInterval(t, wake, debouncing)
			require.EqualValues(t, 1, metadata.Load(), "a turn with a failed claim retry is not repeated before the interval")
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
			issues, err = relay.store.ListIssues(ctx, db.ListIssuesParams{ProjectID: relay.project.ID})
			require.NoError(t, err)
			require.Len(t, issues, 3, "the sync turn ran and stopped at its budget with work remaining")
		})
	}
}

// The real relay handshake reaches a refused reset; the runner gates the whole
// binding until due while preserving its error and serving another project.
func TestRunnerRelayRefusalBackoff(t *testing.T) {
	ctx := t.Context()
	root := newRecoveryRoot(t, "sqlite")
	relay := newRelayMatrixNode(t, "sqlite", "relay-member")
	_, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Retained before compaction", Author: root.account})
	require.NoError(t, err)
	// Use the existing compacted-history bootstrap fixture, rather than merely
	// assuming that an enrolled relay will need a checkpoint.
	_, err = root.store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}).ExecContext(ctx, "DELETE FROM events WHERE project_id=?", root.project.ID)
	require.NoError(t, err)
	var resets, metadata, other atomic.Int32
	var repaired atomic.Bool
	handler := root.http.Config.Handler
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/federation/metadata") {
			metadata.Add(1)
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/federation/relay/reset") {
			resets.Add(1)
			if !repaired.Load() {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"code":"relay_cross_project_links","message":"this daemon's copy of the project has cross-project issue links"}}`))
				return
			}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)
	root.http = proxy
	enrollRelayMatrixReplica(t, root, relay, "spoke-project", false)
	independent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		other.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(independent.Close)
	project, err := relay.store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	_, err = relay.store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: independent.URL, HubProjectID: 42, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	require.NoError(t, relay.credentials.StoreFederationCredential(ctx, project.UID, config.FederationCredential{}))
	wake := federation.NewWakeQueue()
	outcomes := make(chan error, 128)
	recovered := make(chan struct{}, 1)
	runner := &federation.Runner{DB: relay.store, Credentials: relay.credentials, Interval: time.Second, Wake: wake, Debounce: time.Millisecond, OnError: func(err error) {
		select {
		case outcomes <- err:
		default:
		}
	}, OnSpokeResult: func(projectID int64, err error) {
		if projectID == relay.project.ID && err == nil {
			select {
			case recovered <- struct{}{}:
			default:
			}
		}
	}}
	// The runner reads refusal time from this clock, so the test crosses the
	// production one-minute delay without waiting for it.
	refused := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var sinceRefusal atomic.Int64
	runner.SetRefusalClockForTest(func() time.Time { return refused.Add(time.Duration(sinceRefusal.Load())) })
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- runner.Run(runCtx) }()
	defer func() { cancel(); require.ErrorIs(t, <-done, context.Canceled) }()

	if !t.Run("reset refusal", func(t *testing.T) {
		select {
		case <-outcomes:
		case <-time.After(10 * time.Second):
			t.Fatal("runner did not complete a pass")
		}
		require.Equal(t, int32(1), resets.Load())
		status, err := relay.store.FederationSyncStatusByProject(ctx, relay.project.ID)
		require.NoError(t, err)
		require.NotNil(t, status.LastError)
		require.Contains(t, *status.LastError, "/federation/relay/reset")
		require.Contains(t, *status.LastError, "the project on the hub has cross-project issue links")
	}) {
		return
	}
	if !t.Run("not due", func(t *testing.T) {
		before := metadata.Load()
		progress := other.Load()
		sinceRefusal.Store(int64(time.Minute - time.Nanosecond))
		wake.WakeAll()
		//nolint:kennlint // sleeptest: Observe an independent request after the wake without depending on result callback counts.
		require.Eventually(t, func() bool { return other.Load() > progress }, 5*time.Second, 20*time.Millisecond)
		require.Equal(t, before, metadata.Load(), "wake skips the whole refused turn")
		require.Equal(t, int32(1), resets.Load())
	}) {
		return
	}
	t.Run("due retry and recovery", func(t *testing.T) {
		repaired.Store(true)
		// Exercise the production one-minute refusal delay once; lifecycle tests
		// own its full schedule.
		sinceRefusal.Store(int64(time.Minute))
		wake.WakeAll()
		select {
		case <-recovered:
		case <-time.After(10 * time.Second):
			t.Fatal("runner did not retry the refused project once its delay had passed")
		}
		status, err := relay.store.FederationSyncStatusByProject(ctx, relay.project.ID)
		require.NoError(t, err)
		require.Nil(t, status.LastError)
		require.Equal(t, int32(2), resets.Load())
	})
}

// observeRunnerDebounce reports each wake debounce the runner starts. The
// debounce never ends, so a woken runner makes no further pass.
func observeRunnerDebounce(runner *federation.Runner) <-chan struct{} {
	clock := newManualClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	debouncing := make(chan struct{}, 1)
	runner.SetDebounceTimerForTest(func(delay time.Duration) federation.Timer {
		debouncing <- struct{}{}
		return clock.NewTimer(delay)
	})
	return debouncing
}

// requireRunnerWaitsForInterval proves the runner has no turn left to repeat.
// The runner debounces a wake only when it was waiting for its interval; a
// runner that still had a turn to repeat folds the wake into that turn
// instead, and then has no wake left to debounce.
func requireRunnerWaitsForInterval(t *testing.T, wake *federation.WakeQueue, debouncing <-chan struct{}) {
	t.Helper()
	wake.WakeAll()
	select {
	case <-debouncing:
	case <-time.After(20 * time.Second):
		t.Fatal("the runner repeated a turn instead of waiting for its interval")
	}
}

// A relay backlog that keeps the runner repeating budgeted turns must not hold
// back a direct hub's held-poll answer until the backlog drains.
func TestRunnerDeliversHeldPollAnswersDuringARelayBacklog(t *testing.T) {
	ctx := t.Context()
	busy := newRelayMatrixNode(t, "sqlite", "busy-member")
	relay := newRelayMatrixNode(t, "sqlite", "relay-member")
	project, err := busy.store.CreateProject(ctx, "busy-project")
	require.NoError(t, err)
	busy.project = project
	_, err = busy.store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public := busy.signer.PrivateKey.Public().(ed25519.PublicKey)
	require.NoError(t, busy.store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: busy.store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	enrollRelayMatrixReplica(t, busy, relay, "busy-alias", false)
	busyReplica, err := relay.store.ProjectByUID(ctx, project.UID)
	require.NoError(t, err)

	// A direct hub that holds polls, joined by the same daemon.
	hubStore := openRelayMatrixStore(t, "sqlite", false)
	hub := daemon.NewServer(daemon.ServerConfig{DB: hubStore, StartedAt: time.Now().UTC()})
	t.Cleanup(func() { require.NoError(t, hub.Close()) })
	var held atomic.Int64
	hubHandler := hub.Handler()
	hubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The spoke holds a poll, or a watch where the hub takes watches.
		if r.URL.Query().Has("wait") && (strings.HasSuffix(r.URL.Path, "/federation/events") || strings.HasSuffix(r.URL.Path, "/federation/events:watch")) {
			held.Add(1)
		}
		hubHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(hubServer.Close)
	hubProject, err := hubStore.CreateProject(ctx, "direct-project")
	require.NoError(t, err)
	_, err = hubStore.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: hubProject.ID, Role: db.FederationRoleHub, HubProjectID: hubProject.ID, HubProjectUID: hubProject.UID, Enabled: true})
	require.NoError(t, err)
	enrollment, err := hubStore.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token: "direct-pull-token", SpokeInstanceUID: relay.store.InstanceUID(),
		ProjectID: &hubProject.ID, Capabilities: "pull", Actor: "tester",
	})
	require.NoError(t, err)
	direct, err := relay.store.CreateProjectWithUID(ctx, "direct-project", hubProject.UID)
	require.NoError(t, err)
	_, err = relay.store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: direct.ID, Role: db.FederationRoleSpoke, HubURL: hubServer.URL, HubProjectID: hubProject.ID, HubProjectUID: hubProject.UID, Enabled: true})
	require.NoError(t, err)
	require.NoError(t, relay.credentials.StoreFederationCredential(ctx, hubProject.UID, config.FederationCredential{HubURL: hubServer.URL, HubProjectID: hubProject.ID, Token: enrollment.Token}))

	wake := federation.NewWakeQueue()
	runner := &federation.Runner{DB: relay.store, Credentials: relay.credentials, Interval: time.Hour, Wake: wake, Debounce: time.Millisecond}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- runner.Run(runCtx) }()
	defer func() { cancel(); require.ErrorIs(t, <-done, context.Canceled) }()
	//nolint:kennlint // sleeptest: The runner holds its poll at the direct hub over real HTTP.
	require.Eventually(t, func() bool { return held.Load() > 0 }, 20*time.Second, 20*time.Millisecond, "the runner never held a poll at the direct hub")

	t.Cleanup(federation.SetRelaySyncTurnBudgetForTest(1, 2))
	const backlog = 400
	for i := range backlog {
		_, _, err := busy.store.CreateIssue(db.WithRootAttribution(ctx, busy.signer, busy.account), db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("Busy backlog %d", i), Author: "assistant"})
		require.NoError(t, err)
	}
	mirrored := func() int {
		issues, err := relay.store.ListIssues(ctx, db.ListIssuesParams{ProjectID: busyReplica.ID})
		require.NoError(t, err)
		return len(issues)
	}
	wake.WakeAll()
	//nolint:kennlint // sleeptest: The runner drives real HTTP relay hops; bounded polling observes the mirrored projection.
	// Several budgeted turns have run, so the runner is past its full pass and
	// serves only the backlog.
	require.Eventually(t, func() bool { return mirrored() >= 10 }, 20*time.Second, 5*time.Millisecond, "the backlog never started")

	// Commit through the hub's API, which wakes its held polls.
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/api/v1/projects/%d/issues", hubServer.URL, hubProject.ID),
		strings.NewReader(`{"actor":"tester","title":"Committed during the backlog"}`))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request) //nolint:gosec // test-owned loopback hub
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusOK, response.StatusCode)
	delivered := func() bool {
		issues, err := relay.store.ListIssues(ctx, db.ListIssuesParams{ProjectID: direct.ID})
		require.NoError(t, err)
		return len(issues) == 1
	}
	//nolint:kennlint // sleeptest: The runner pulls the direct hub over real HTTP.
	require.Eventually(t, delivered, 60*time.Second, 5*time.Millisecond)
	require.Less(t, mirrored(), backlog, "the direct hub's event waited for the relay backlog to drain")
}
