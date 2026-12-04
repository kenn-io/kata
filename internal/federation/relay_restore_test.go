package federation_test

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
)

func TestRelayRootRestoreResendsAcknowledgedEvents(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			records := collectPreparedRelayBackupRecords(t, root.store)
			first, source, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "First edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			_, err = root.store.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			second, secondSource, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Second edit", Author: relay.account})
			require.NoError(t, err)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential)
			require.ErrorContains(t, err, "root hub lost")
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, relay)
			proof, err := relay.store.EntityAttribution(ctx, relay.project.UID, "issue", first.UID)
			require.NoError(t, err)
			require.Equal(t, source.UID, proof.EventUID)
			for _, issue := range []db.Issue{first, second} {
				got, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, issue.UID, got.UID)
			}
			counts := map[string]int{source.UID: 0, secondSource.UID: 0}
			for event, err := range restored.ExportEvents(ctx, db.ExportFilter{ProjectID: &root.project.ID}) {
				require.NoError(t, err)
				if _, ok := counts[event.UID]; ok {
					counts[event.UID]++
				}
			}
			require.Equal(t, 1, counts[source.UID])
			require.Equal(t, 1, counts[secondSource.UID])
		})
	}
}

func TestRelayRootRestoreResendsForwardedEvents(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			leaf := newRelayMatrixNode(t, backend, "leaf-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			enrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			records := collectPreparedRelayBackupRecords(t, root.store)
			first, _, err := leaf.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: leaf.project.ID, Title: "Forwarded edit", Author: leaf.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, leaf)
			syncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			second, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Later edit", Author: relay.account})
			require.NoError(t, err)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), "root hub lost")
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, relay)
			for _, issue := range []db.Issue{first, second} {
				_, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
		})
	}
}

func TestRelayRootRestoreWithOtherRelayHistory(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			other := newRelayMatrixNode(t, backend, "other-member")
			leaf := newRelayMatrixNode(t, backend, "leaf-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			enrollRelayMatrixReplica(t, root, other, "other-project", true)
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, other)
			enrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			syncRelayMatrixNode(t, leaf)
			records := collectPreparedRelayBackupRecords(t, root.store)
			_, _, err := other.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: other.project.ID, Title: "Other edit", Author: other.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, other)
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, leaf)
			first, _, err := leaf.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: leaf.project.ID, Title: "Leaf edit", Author: leaf.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, leaf)
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, leaf)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			_, _, err = relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Later edit", Author: relay.account})
			require.NoError(t, err)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), "root hub lost")
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, leaf)
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, leaf)
			_, err = restored.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			rootProof, err := restored.EntityAttribution(ctx, root.project.UID, "issue", first.UID)
			require.NoError(t, err)
			relayProof, err := relay.store.EntityAttribution(ctx, relay.project.UID, "issue", first.UID)
			require.NoError(t, err)
			require.Equal(t, rootProof, relayProof)
		})
	}
}

func TestRelayRootRestorePreparedCheckpoint(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			creator := root.store.(interface {
				CreateRelayReset(context.Context, string, db.RootAttributionSigner) (db.RelayResetCheckpoint, error)
			})
			_, err = creator.CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
			require.NoError(t, err)
			records := collectPreparedRelayBackupRecords(t, root.store)
			syncRelayMatrixNode(t, relay)
			first, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "First edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			second, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Second edit", Author: relay.account})
			require.NoError(t, err)
			binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), "root hub lost")
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, relay)
			for _, issue := range []db.Issue{first, second} {
				_, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
		})
	}
}

func TestRelayRootRestoreKeepsQuarantine(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			var reject atomic.Bool
			upstream := root.http
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if reject.Load() && strings.HasSuffix(r.URL.Path, "/relay:accept") {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"status":400,"error":{"code":"relay_invalid","message":"rejected"}}`))
					return
				}
				upstream.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)
			root.http = proxy
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			records := collectPreparedRelayBackupRecords(t, root.store)
			_, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "First edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			held, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Held edit", Author: relay.account})
			require.NoError(t, err)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			reject.Store(true)
			require.Error(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential))
			active, err := relay.store.ActiveFederationQuarantinesByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.Len(t, active, 1)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			reject.Store(false)
			require.ErrorIs(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), db.ErrFederationPushQuarantined)
			_, err = restored.IssueByUID(ctx, held.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}

func TestRelayRootRestoreLeafReceipt(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, collision := range []bool{false, true} {
			name := backend + "/no-collision"
			if collision {
				name = backend + "/collision"
			}
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				root := newRecoveryRoot(t, backend)
				relay := newRelayMatrixNode(t, backend, "relay-member")
				leaf := newRelayMatrixNode(t, backend, "leaf-member")
				enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
				syncRelayMatrixNode(t, relay)
				enrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
				syncRelayMatrixNode(t, leaf)
				backup := collectPreparedRelayBackupRecords(t, root.store)
				if collision {
					other := newRelayMatrixNode(t, backend, "other-member")
					enrollRelayMatrixReplica(t, root, other, "other-project", true)
					_, _, err := other.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: other.project.ID, Title: "Other edit", Author: other.account})
					require.NoError(t, err)
					syncRelayMatrixNode(t, other)
					syncRelayMatrixNode(t, relay)
					syncRelayMatrixNode(t, leaf)
				}
				first, _, err := leaf.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: leaf.project.ID, Title: "Leaf edit", Author: leaf.account})
				require.NoError(t, err)
				syncRelayMatrixNode(t, leaf)
				syncRelayMatrixNode(t, relay)
				syncRelayMatrixNode(t, leaf)
				old, err := leaf.store.EntityAttribution(ctx, leaf.project.UID, "issue", first.UID)
				require.NoError(t, err)
				pin, err := leaf.store.RootAuthority(ctx, leaf.project.UID)
				require.NoError(t, err)
				require.NoError(t, db.VerifyRootReceipt(pin, old))
				restored := newRelayBackupRestoreStore(t, backend)
				require.NoError(t, restored.ImportReplay(ctx, backup, db.ImportOptions{}))
				root.store = restored
				root.serve(t)
				second, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Later edit", Author: relay.account})
				require.NoError(t, err)
				binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), "root hub lost")
				syncRelayMatrixNode(t, relay)
				syncRelayMatrixNode(t, leaf)
				syncRelayMatrixNode(t, relay)
				syncRelayMatrixNode(t, leaf)
				_, err = leaf.store.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				_, err = leaf.store.IssueByUID(ctx, second.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				rootProof, err := restored.EntityAttribution(ctx, root.project.UID, "issue", first.UID)
				require.NoError(t, err)
				require.NotEqual(t, old, rootProof)
				require.NoError(t, db.VerifyRootReceipt(pin, rootProof))
				got, err := leaf.store.EntityAttribution(ctx, leaf.project.UID, "issue", first.UID)
				if collision {
					require.ErrorIs(t, err, db.ErrNotFound)
					secondProof, err := leaf.store.EntityAttribution(ctx, leaf.project.UID, "issue", second.UID)
					require.NoError(t, err)
					require.Equal(t, old.Sequence, secondProof.Sequence)
				} else {
					require.NoError(t, err)
					require.Equal(t, old, got)
					require.NoError(t, db.VerifyRootReceipt(pin, got))
				}
			})
		}
	}
}

func TestRelayRewindPreservesOtherStreams(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			upstream, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Upstream edit", Author: root.account})
			require.NoError(t, err)
			artifact := relayBackupArtifact(t, root, upstream)
			_, err = root.store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artifact)
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			proof, err := relay.store.EntityAttribution(ctx, relay.project.UID, "issue", upstream.UID)
			require.NoError(t, err)
			for _, title := range []string{"First edit", "Second edit"} {
				_, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: title, Author: relay.account})
				require.NoError(t, err)
			}
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			offered, err := relay.store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamEvent, 10)
			require.NoError(t, err)
			require.Len(t, offered, 2)
			require.NoError(t, relay.store.AckRelayDeliveries(ctx, binding.RelayConfig.BindingUID, 1, db.RelayStreamEvent, offered[1].Sequence, offered[1].Digest))
			// Seed a nonzero outbound receipt cursor to verify rewind leaves it alone.
			executor := relay.store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			query := `UPDATE federation_relay_cursors SET emitted_through=17,acknowledged_through=13 WHERE binding_uid=? AND reset_epoch=1 AND stream=?`
			if backend == "postgres" {
				query = `UPDATE federation_relay_cursors SET emitted_through=17,acknowledged_through=13 WHERE binding_uid=$1 AND reset_epoch=1 AND stream=$2`
			}
			_, err = executor.ExecContext(ctx, query, binding.RelayConfig.BindingUID, db.RelayStreamReceipt)
			require.NoError(t, err)
			before := relayDeliveryState(t, relay.store, binding.RelayConfig.BindingUID)
			beforeAttribution := relayAttributionState(t, relay.store, relay.project.ID)
			require.NotEmpty(t, before.inbox[db.RelayStreamEvent])
			require.NotEmpty(t, before.inbox[db.RelayStreamReceipt])
			require.NotEmpty(t, before.inbox[db.RelayStreamArtifact])
			for _, stream := range []string{db.RelayStreamEvent, db.RelayStreamReceipt} {
				require.Positive(t, before.cursors[stream].OfferedThrough)
				require.Positive(t, before.cursors[stream].AcceptedThrough)
			}
			require.Equal(t, int64(17), before.cursors[db.RelayStreamReceipt].EmittedThrough)
			require.Equal(t, int64(13), before.cursors[db.RelayStreamReceipt].AcknowledgedThrough)
			count, err := relay.store.RewindRelayDeliveries(ctx, binding.RelayConfig.BindingUID, 1, offered[0].Sequence)
			require.NoError(t, err)
			require.Equal(t, 1, count)
			after := relayDeliveryState(t, relay.store, binding.RelayConfig.BindingUID)
			for _, stream := range []string{db.RelayStreamEvent, db.RelayStreamReceipt} {
				require.Empty(t, after.inbox[stream])
				require.Zero(t, after.cursors[stream].OfferedThrough)
				require.Zero(t, after.cursors[stream].AcceptedThrough)
			}
			require.Equal(t, before.inbox[db.RelayStreamArtifact], after.inbox[db.RelayStreamArtifact])
			require.Equal(t, before.cursors[db.RelayStreamArtifact], after.cursors[db.RelayStreamArtifact])
			require.Equal(t, before.cursors[db.RelayStreamReceipt].EmittedThrough, after.cursors[db.RelayStreamReceipt].EmittedThrough)
			require.Equal(t, before.cursors[db.RelayStreamReceipt].AcknowledgedThrough, after.cursors[db.RelayStreamReceipt].AcknowledgedThrough)
			retained, err := relay.store.EntityAttribution(ctx, relay.project.UID, "issue", upstream.UID)
			require.NoError(t, err)
			require.Equal(t, proof, retained)
			require.ElementsMatch(t, beforeAttribution, relayAttributionState(t, relay.store, relay.project.ID))
			reopened, err := relay.store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamEvent, 10)
			require.NoError(t, err)
			require.Equal(t, offered[1:], reopened)
		})
	}
}

type relayState struct {
	inbox   map[string][]db.RelayInboxExport
	cursors map[string]db.RelayCursorExport
}

func relayDeliveryState(t *testing.T, store db.Storage, binding string) relayState {
	t.Helper()
	state := relayState{inbox: make(map[string][]db.RelayInboxExport), cursors: make(map[string]db.RelayCursorExport)}
	for record, err := range store.ExportRelayState(t.Context()) {
		require.NoError(t, err)
		switch value := record.(type) {
		case *db.RelayInboxExport:
			if value.BindingUID == binding {
				state.inbox[value.Stream] = append(state.inbox[value.Stream], *value)
			}
		case *db.RelayCursorExport:
			if value.BindingUID == binding {
				state.cursors[value.Stream] = *value
			}
		}
	}
	return state
}

func relayAttributionState(t *testing.T, store db.Storage, projectID int64) []db.ImportRecord {
	t.Helper()
	var records []db.ImportRecord
	for record, err := range store.ExportAttribution(t.Context(), db.ExportFilter{ProjectID: &projectID}) {
		require.NoError(t, err)
		if record.ImportKind() == "federation_event_provenance" || record.ImportKind() == "federation_entity_provenance" {
			records = append(records, record)
		}
	}
	require.NotEmpty(t, records)
	return records
}
