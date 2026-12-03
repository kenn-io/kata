package federation_test

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/federation"
)

func TestRelayRestoreIdleAndRetainedRootEdit(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, rootEdit := range []bool{false, true} {
			name := "idle"
			if rootEdit {
				name = "root_edit"
			}
			t.Run(backend+"/"+name, func(t *testing.T) {
				root := newRecoveryRoot(t, backend)
				relay := newRelayMatrixNode(t, backend, "relay-member")
				enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
				syncRelayMatrixNode(t, relay)
				backup := collectPreparedRelayBackupRecords(t, root.store)
				a, _, err := relay.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Relay edit", Author: relay.account})
				require.NoError(t, err)
				syncRelayMatrixNode(t, relay)
				var rootIssue db.Issue
				var newerBackup []db.ImportRecord
				if rootEdit {
					rootIssue, _, err = root.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Root edit", Author: root.account})
					require.NoError(t, err)
					syncRelayMatrixNode(t, relay)
					newerBackup = collectPreparedRelayBackupRecords(t, root.store)
				}
				restored := newRelayBackupRestoreStore(t, backend)
				require.NoError(t, restored.ImportReplay(t.Context(), backup, db.ImportOptions{}))
				root.store = restored
				root.serve(t)
				binding, err := relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
				require.NoError(t, err)
				err = federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential)
				require.ErrorContains(t, err, "root hub lost")
				for range 5 {
					binding, err = relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
					require.NoError(t, err)
					err = federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential)
					if err == nil || rootEdit && err != nil && binding.RelayConfig.UpstreamRestored {
						break
					}
				}
				if rootEdit {
					require.ErrorContains(t, err, "checkpoint lacks")
					binding, err = relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
					require.NoError(t, err)
					err = federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential)
					require.ErrorContains(t, err, "checkpoint lacks")
					_, err = relay.store.IssueByUID(t.Context(), rootIssue.UID, db.IncludeDeletedNo)
					require.NoError(t, err)
					newer := newRelayBackupRestoreStore(t, backend)
					require.NoError(t, newer.ImportReplay(t.Context(), newerBackup, db.ImportOptions{}))
					root.store = newer
					root.serve(t)
					binding, err = relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
					require.NoError(t, err)
					require.NoError(t, federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential))
				} else {
					require.NoError(t, err)
				}
				_, err = root.store.IssueByUID(t.Context(), a.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			})
		}
	}
}

func TestRelayRestorePublishesCheckpoint(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			backup := collectPreparedRelayBackupRecords(t, root.store)
			_, _, err := relay.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Relay edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(t.Context(), backup, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			binding, err := relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential), "root hub lost")
			_, _, err = root.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: root.project.ID, Title: "New root edit", Author: root.account})
			require.NoError(t, err)
			binding, err = relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			var published []db.Event
			err = federation.SyncFederationOnceWithPulledEvents(t.Context(), relay.store, binding, relay.credential, clientpkg.Opts{}, func(_ int64, events []db.Event) { published = append(published, events...) })
			require.NoError(t, err)
			require.NotEmpty(t, published)
			require.Equal(t, db.ProjectScopeResetEventType, published[0].Type)
			require.Positive(t, published[0].ID)
		})
	}
}

// The receipt is withheld after the root accepts A, reproducing the clean-status loss.
func TestRelayRestoreBeforeReceipt(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			before, _, err := root.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Earlier edit", Author: root.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			backup := collectPreparedRelayBackupRecords(t, root.store)
			original := *root.handler.Load()
			blocked := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/federation/relay") && r.URL.Query().Get("stream") == db.RelayStreamReceipt {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				original.ServeHTTP(w, r)
			}))
			root.handler.Store(&blocked)
			a, aEvent, err := relay.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: relay.project.ID, Title: "First edit", Author: relay.account})
			require.NoError(t, err)
			binding, err := relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.Error(t, federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential))
			_, err = root.store.IssueByUID(t.Context(), a.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			cursor, err := relay.store.RelayAcknowledgedThrough(t.Context(), binding.RelayConfig.BindingUID, binding.RelayConfig.ResetEpoch, db.RelayStreamEvent)
			require.NoError(t, err)
			require.Positive(t, cursor)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(t.Context(), backup, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			b, bEvent, err := relay.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Later edit", Author: relay.account})
			require.NoError(t, err)
			binding, err = relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential), "root hub lost")
			_, err = root.store.IssueByUID(t.Context(), b.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
			binding, err = relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential))
			_, err = root.store.IssueByUID(t.Context(), before.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = root.store.IssueByUID(t.Context(), a.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = root.store.IssueByUID(t.Context(), b.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			events, err := root.store.EventsByUIDs(t.Context(), root.project.ID, []string{aEvent.UID, bEvent.UID})
			require.NoError(t, err)
			require.Len(t, events, 2)
		})
	}
}

func TestRelayRestoreDuringPush(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			backup := collectPreparedRelayBackupRecords(t, root.store)
			a, _, err := relay.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: relay.project.ID, Title: "First edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(t.Context(), backup, db.ImportOptions{}))
			original := *root.handler.Load()
			swapped := false
			intercepted := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/federation/relay:accept") {
					raw, readErr := io.ReadAll(r.Body)
					if readErr != nil {
						http.Error(w, readErr.Error(), http.StatusBadRequest)
						return
					}
					r.Body = io.NopCloser(bytes.NewReader(raw))
					var batch db.RelayBatch
					if json.Unmarshal(raw, &batch) == nil && batch.Stream == db.RelayStreamEvent && len(batch.Envelopes) > 0 {
						root.store = restored
						root.serve(t)
						swapped = true
						(*root.handler.Load()).ServeHTTP(w, r)
						return
					}
				}
				original.ServeHTTP(w, r)
			}))
			root.handler.Store(&intercepted)
			b, _, err := relay.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Later edit", Author: relay.account})
			require.NoError(t, err)
			binding, err := relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential), "root hub lost")
			require.True(t, swapped)
			_, err = root.store.IssueByUID(t.Context(), b.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
			quarantines, err := relay.store.ActiveFederationQuarantinesByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.Empty(t, quarantines)
			binding, err = relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential))
			_, err = root.store.IssueByUID(t.Context(), a.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = root.store.IssueByUID(t.Context(), b.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestRelayRestoreWithExistingQuarantine(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			backup := collectPreparedRelayBackupRecords(t, root.store)
			_, _, err := relay.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Relay edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			binding, err := relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			_, err = relay.store.RecordFederationQuarantine(t.Context(), db.RecordFederationQuarantineParams{ProjectID: relay.project.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: 1, LastEventID: 1, EventUIDs: []string{relay.project.UID}, Error: "incompatible peer", RelayBindingUID: binding.RelayConfig.BindingUID, RelayResetEpoch: binding.RelayConfig.ResetEpoch})
			require.NoError(t, err)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(t.Context(), backup, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			require.ErrorContains(t, federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential), "root hub lost")
			binding, err = relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.True(t, binding.RelayConfig.UpstreamRestored)
			active, err := relay.store.ActiveFederationQuarantinesByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.Len(t, active, 1)
		})
	}
}

func TestRelayLostAcceptanceResponseDoesNotLookLikeRestore(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			original := *root.handler.Load()
			lost := false
			intercepted := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !lost && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/federation/relay:accept") {
					raw, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					r.Body = io.NopCloser(bytes.NewReader(raw))
					var batch db.RelayBatch
					if json.Unmarshal(raw, &batch) == nil && batch.Stream == db.RelayStreamEvent && len(batch.Envelopes) > 0 {
						recorder := httptest.NewRecorder()
						original.ServeHTTP(recorder, r)
						if recorder.Code != http.StatusOK {
							w.WriteHeader(recorder.Code)
							_, _ = w.Write(recorder.Body.Bytes())
							return
						}
						lost = true
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
				}
				original.ServeHTTP(w, r)
			}))
			root.handler.Store(&intercepted)
			issue, event, err := relay.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Relay edit", Author: relay.account})
			require.NoError(t, err)
			binding, err := relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.Error(t, federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential))
			require.True(t, lost)
			require.NoError(t, federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential))
			binding, err = relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.False(t, binding.RelayConfig.UpstreamRestored)
			_, err = root.store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			events, err := root.store.EventsByUIDs(t.Context(), root.project.ID, []string{event.UID})
			require.NoError(t, err)
			require.Len(t, events, 1)
		})
	}
}

func TestRelayRestoreRecoversChildEdit(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			child := newRelayMatrixNode(t, backend, "child-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			enrollRelayMatrixReplica(t, relay, child, "child-project", true)
			syncRelayMatrixNode(t, child)
			backup := collectPreparedRelayBackupRecords(t, root.store)
			issue, event, err := child.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: child.project.ID, Title: "Child edit", Author: child.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, child)
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, child)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(t.Context(), backup, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			binding, err := relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential), "root hub lost")
			binding, err = relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential))
			syncRelayMatrixNode(t, child)
			_, err = root.store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			events, err := root.store.EventsByUIDs(t.Context(), root.project.ID, []string{event.UID})
			require.NoError(t, err)
			require.Len(t, events, 1)
		})
	}
}

func TestRelayRestoreResumesAfterCheckpointFailure(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := newRecoveryRoot(t, backend)
			location := filepath.Join(t.TempDir(), "relay.db")
			if backend == "postgres" {
				var cleanup func()
				location, cleanup = pgstoretest.NewDatabase(t, t.Context())
				t.Cleanup(cleanup)
			}
			open := func() db.Storage {
				if backend == "sqlite" {
					store, err := sqlitestore.Open(t.Context(), location)
					require.NoError(t, err)
					return store
				}
				store, err := pgstore.Open(t.Context(), location)
				require.NoError(t, err)
				return store
			}
			relay := newRelayMatrixNodeFromStore(t, open(), "relay-member")
			t.Cleanup(func() { require.NoError(t, relay.store.Close()) })
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			backup := collectPreparedRelayBackupRecords(t, root.store)
			a, _, err := relay.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Relay edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(t.Context(), backup, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			binding, err := relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential), "root hub lost")
			original := *root.handler.Load()
			blocked := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/federation/relay/reset") {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				original.ServeHTTP(w, r)
			}))
			root.handler.Store(&blocked)
			binding, err = relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.Error(t, federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential))
			_, err = root.store.IssueByUID(t.Context(), a.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			binding, err = relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.True(t, binding.RelayConfig.UpstreamRestored)
			require.NoError(t, relay.store.Close())
			relay.store = open()
			relay.serve(t)
			binding, err = relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.True(t, binding.RelayConfig.UpstreamRestored)
			root.handler.Store(&original)
			require.NoError(t, federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential))
			binding, err = relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.False(t, binding.RelayConfig.UpstreamRestored)
		})
	}
}

func TestRelayRestoreRefreshesPreviousCheckpoint(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root, relay := relayResetRecoveryRoot(t, backend)
			old, _, err := root.store.CreateIssue(db.WithRootAttribution(t.Context(), root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Old issue", Author: root.account})
			require.NoError(t, err)
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			_, err = root.store.PurgeIssue(t.Context(), old.ID, "admin", nil)
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, relay)
			binding, err := relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			oldEpoch := binding.RelayConfig.ResetEpoch
			require.Greater(t, oldEpoch, int64(1))
			backup := collectPreparedRelayBackupRecords(t, root.store)
			issue, _, err := relay.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: relay.project.ID, Title: "New edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(t.Context(), backup, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			binding, err = relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential), "root hub lost")
			binding, err = relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(t.Context(), relay.store, binding, relay.credential))
			binding, err = relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			require.Greater(t, binding.RelayConfig.ResetEpoch, oldEpoch)
			_, err = root.store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}
