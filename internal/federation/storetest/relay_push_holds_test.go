package storetest

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/jsonl"
	"go.kenn.io/kata/internal/uid"
)

func insertPoisonRelayEventForIssue(t *testing.T, node *federationtest.RelayMatrixNode, baseEvent db.Event) db.RemoteEvent {
	t.Helper()
	source := db.RemoteEventFromStored(baseEvent)
	var err error
	source.EventUID, err = uid.New()
	require.NoError(t, err)
	source.Type = "issue.future_operation"
	source.HLCCounter++
	source.ContentHash, err = db.EventContentHash(db.EventHashInput{
		UID:               source.EventUID,
		OriginInstanceUID: source.OriginInstanceUID,
		ProjectUID:        source.ProjectUID,
		ProjectName:       source.ProjectName,
		IssueUID:          source.IssueUID,
		RelatedIssueUID:   source.RelatedIssueUID,
		Type:              source.Type,
		Actor:             source.Actor,
		HLCPhysicalMS:     source.HLCPhysicalMS,
		HLCCounter:        source.HLCCounter,
		CreatedAt:         source.CreatedAt.UTC().Format(db.EventTimestampFormat),
		Payload:           source.Payload,
	})
	require.NoError(t, err)
	inserted, err := node.Store.InsertRemoteEvent(t.Context(), node.Project.ID, source)
	require.NoError(t, err)
	require.True(t, inserted)
	return source
}

// Per-task relay push hold isolates a single poisoned task while unrelated
// healthy tasks keep syncing in both directions, absorbs later edits to the
// held task into the same hold, and preserves valid full backups.
func TestRelayPushHoldIsolatesBadTaskAndSyncsHealthyBothWays(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", true)

			badIssue, badCreated, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Bad task", Author: spoke.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// Queue poison event on badIssue + healthy spoke task + healthy hub task.
			poison := insertPoisonRelayEventForIssue(t, spoke, badCreated)
			healthySpoke, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Healthy spoke task", Author: spoke.Account,
			})
			require.NoError(t, err)
			healthyHub, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Healthy hub task", Author: root.Account,
			})
			require.NoError(t, err)

			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)

			// Sync reports ErrFederationPushQuarantined summarizing the hold, yet
			// healthy work in both directions must still converge.
			err = federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential)
			require.ErrorIs(t, err, federation.ErrFederationPushQuarantined)

			_, err = root.Store.IssueByUID(ctx, healthySpoke.UID, db.IncludeDeletedNo)
			require.NoError(t, err, "healthy spoke task must reach hub despite bad task hold")
			_, err = spoke.Store.IssueByUID(ctx, healthyHub.UID, db.IncludeDeletedNo)
			require.NoError(t, err, "healthy hub task must pull to spoke despite bad task hold")

			holds, err := spoke.Store.ActiveRelayPushHolds(ctx, binding.RelayConfig.BindingUID)
			require.NoError(t, err)
			require.Len(t, holds, 1)
			require.Contains(t, holds[0].Subjects, badIssue.UID)
			heldUIDs := make([]string, len(holds[0].Envelopes))
			for i, env := range holds[0].Envelopes {
				heldUIDs[i] = env.SourceUID
			}
			require.Contains(t, heldUIDs, poison.EventUID)

			// A follow-up edit to the held task is absorbed into the same hold while
			// another brand-new healthy task still syncs cleanly.
			newTitle := "Bad task edited while held"
			_, followUpEv, changed, err := spoke.Store.EditIssue(ctx, db.EditIssueParams{
				IssueID: badIssue.ID, Title: &newTitle, Actor: spoke.Account,
			})
			require.NoError(t, err)
			require.True(t, changed)
			healthySpoke2, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Second healthy spoke task", Author: spoke.Account,
			})
			require.NoError(t, err)

			err = federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential)
			require.ErrorIs(t, err, federation.ErrFederationPushQuarantined)

			_, err = root.Store.IssueByUID(ctx, healthySpoke2.UID, db.IncludeDeletedNo)
			require.NoError(t, err, "second healthy task must still reach hub")
			hubBad, err := root.Store.IssueByUID(ctx, badIssue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "Bad task", hubBad.Title, "held task follow-up must stay held")

			holds, err = spoke.Store.ActiveRelayPushHolds(ctx, binding.RelayConfig.BindingUID)
			require.NoError(t, err)
			require.Len(t, holds, 1)
			heldUIDs = make([]string, len(holds[0].Envelopes))
			for i, env := range holds[0].Envelopes {
				heldUIDs[i] = env.SourceUID
			}
			require.Contains(t, heldUIDs, followUpEv.UID)

			require.NoError(t, jsonl.Export(ctx, spoke.Store, io.Discard, jsonl.ExportOptions{IncludeDeleted: true}))
		})
	}
}

// Linked tasks are held together with a refused task, and a poisoned event
// inside a close/reopen span holds the entire overlapping span without ever
// splitting close from reopen, while unrelated healthy tasks keep syncing.
func TestRelayPushHoldLinkedGroupAndOverlappingCloseReopenSpan(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend+"/linked-group", func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)

			bad, badCreated, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Bad anchor", Author: spoke.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// Poison bad, create linked task + link it to bad, and create unrelated healthy task.
			insertPoisonRelayEventForIssue(t, spoke, badCreated)
			linked, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Linked task", Author: spoke.Account,
			})
			require.NoError(t, err)
			_, _, err = spoke.Store.CreateLinkAndEvent(ctx,
				db.CreateLinkParams{FromIssueID: linked.ID, ToIssueID: bad.ID, Type: "blocks", Author: spoke.Account},
				db.LinkEventParams{
					EventType:    "issue.linked",
					EventIssueID: linked.ID,
					FromShortID:  linked.ShortID,
					FromUID:      linked.UID,
					ToShortID:    bad.ShortID,
					ToUID:        bad.UID,
					Actor:        spoke.Account,
				},
			)
			require.NoError(t, err)
			healthy, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Unrelated healthy task", Author: spoke.Account,
			})
			require.NoError(t, err)

			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential)
			require.ErrorIs(t, err, federation.ErrFederationPushQuarantined)

			_, err = root.Store.IssueByUID(ctx, healthy.UID, db.IncludeDeletedNo)
			require.NoError(t, err, "unrelated healthy task must sync")
			_, err = root.Store.IssueByUID(ctx, linked.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound, "linked task must be held with poisoned anchor")
		})

		t.Run(backend+"/overlapping-close-reopen-span", func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)

			recIssue, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Recurring task", Author: spoke.Account,
			})
			require.NoError(t, err)
			bad, badCreated, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Poisoned inside span", Author: spoke.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// Queue: [healthyBefore, close(rec), poison(bad), reopen(rec), healthyAfter].
			healthyBefore, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Healthy before span", Author: spoke.Account,
			})
			require.NoError(t, err)
			_, _, _, err = spoke.Store.CloseIssue(ctx, recIssue.ID, "done", spoke.Account, "closed", nil)
			require.NoError(t, err)
			insertPoisonRelayEventForIssue(t, spoke, badCreated)
			_, _, _, err = spoke.Store.ReopenIssue(ctx, recIssue.ID, spoke.Account)
			require.NoError(t, err)
			healthyAfter, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Healthy after span", Author: spoke.Account,
			})
			require.NoError(t, err)

			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential)
			require.ErrorIs(t, err, federation.ErrFederationPushQuarantined)

			// Healthy before and after span both sync; the overlapping close/reopen span
			// is held whole (hub never sees recIssue split into closed-without-reopen).
			_, err = root.Store.IssueByUID(ctx, healthyBefore.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = root.Store.IssueByUID(ctx, healthyAfter.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			holds, err := spoke.Store.ActiveRelayPushHolds(ctx, binding.RelayConfig.BindingUID)
			require.NoError(t, err)
			require.Len(t, holds, 1)
			require.Contains(t, holds[0].Subjects, recIssue.UID)
			require.Contains(t, holds[0].Subjects, bad.UID)
		})
	}
}

// Retrying a push hold after later healthy tasks advanced acknowledged_through
// re-queues the held task at the tail of the active epoch with original source
// UID/hash intact and converges cleanly.
func TestRelayPushHoldRetryTailRequeueAfterHealthyAdvances(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)

			heldIssue, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Temporarily refused task", Author: spoke.Account,
			})
			require.NoError(t, err)
			healthyIssue, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Healthy task after refused", Author: spoke.Account,
			})
			require.NoError(t, err)

			// Reject any relay:accept batch containing heldIssue until released.
			var refuseHeld atomic.Bool
			refuseHeld.Store(true)
			handler := root.HTTP.Config.Handler
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if refuseHeld.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/federation/relay:accept") {
					raw, readErr := io.ReadAll(r.Body)
					require.NoError(t, readErr)
					r.Body = io.NopCloser(bytes.NewReader(raw))
					var batch db.RelayBatch
					if json.Unmarshal(raw, &batch) == nil && batch.Stream == db.RelayStreamEvent {
						for _, env := range batch.Envelopes {
							if src, decErr := db.DecodeRelaySourceEvent(env.Body); decErr == nil && src.IssueUID != nil && *src.IssueUID == heldIssue.UID {
								w.Header().Set("Content-Type", "application/json")
								w.WriteHeader(http.StatusBadRequest)
								_, _ = w.Write([]byte(`{"status":400,"error":{"code":"relay_invalid","message":"temporary validation failure"}}`))
								return
							}
						}
					}
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)

			cred := spoke.Credential
			cred.HubURL = proxy.URL
			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)

			err = federation.SyncFederationOnce(ctx, spoke.Store, binding, cred)
			require.ErrorIs(t, err, federation.ErrFederationPushQuarantined)

			// Healthy task synced (advancing acknowledged_through past heldIssue's sequence).
			_, err = root.Store.IssueByUID(ctx, healthyIssue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = root.Store.IssueByUID(ctx, heldIssue.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)

			holds, err := spoke.Store.ActiveRelayPushHolds(ctx, binding.RelayConfig.BindingUID)
			require.NoError(t, err)
			require.Len(t, holds, 1)

			// Lift the refusal, retry the hold (Case B tail re-queue), and converge.
			refuseHeld.Store(false)
			_, err = spoke.Store.RetryFederationQuarantine(ctx, db.RetryFederationQuarantineParams{
				ID: holds[0].QuarantineID, ProjectID: spoke.Project.ID, Actor: "local-owner", Reason: "validation fixed",
			})
			require.NoError(t, err)

			require.NoError(t, federation.SyncFederationOnce(ctx, spoke.Store, binding, cred))
			require.NoError(t, jsonl.Export(ctx, spoke.Store, io.Discard, jsonl.ExportOptions{IncludeDeleted: true}))

			mirrored, err := root.Store.IssueByUID(ctx, heldIssue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, heldIssue.Title, mirrored.Title)
		})
	}
}

// An active per-task push hold survives an unrelated root purge reset (which
// advances reset_epoch), still reports pending push work and blocks detach so
// held changes cannot be silently lost, and converges cleanly once retried.
func TestRelayPushHoldSurvivesUnrelatedRootResetAndBlocksDetach(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)

			purgeTarget, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Unrelated purge target", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			heldIssue, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Held across root reset", Author: spoke.Account,
			})
			require.NoError(t, err)

			var refuseHeld atomic.Bool
			refuseHeld.Store(true)
			handler := root.HTTP.Config.Handler
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if refuseHeld.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/federation/relay:accept") {
					raw, readErr := io.ReadAll(r.Body)
					require.NoError(t, readErr)
					r.Body = io.NopCloser(bytes.NewReader(raw))
					var batch db.RelayBatch
					if json.Unmarshal(raw, &batch) == nil && batch.Stream == db.RelayStreamEvent {
						for _, env := range batch.Envelopes {
							if src, decErr := db.DecodeRelaySourceEvent(env.Body); decErr == nil && src.IssueUID != nil && *src.IssueUID == heldIssue.UID {
								w.Header().Set("Content-Type", "application/json")
								w.WriteHeader(http.StatusBadRequest)
								_, _ = w.Write([]byte(`{"status":400,"error":{"code":"relay_invalid","message":"temporarily held"}}`))
								return
							}
						}
					}
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)

			cred := spoke.Credential
			cred.HubURL = proxy.URL
			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			epochBefore := binding.RelayConfig.ResetEpoch

			// Hold heldIssue.
			err = federation.SyncFederationOnce(ctx, spoke.Store, binding, cred)
			require.ErrorIs(t, err, federation.ErrFederationPushQuarantined)

			// Unrelated purge on root creates a new root reset epoch.
			_, err = root.Store.PurgeIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), purgeTarget.ID, root.Account, new("cleanup"))
			require.NoError(t, err)

			// Spoke installs the unrelated reset while preserving the active push hold.
			err = federation.SyncFederationOnce(ctx, spoke.Store, binding, cred)
			require.ErrorIs(t, err, federation.ErrFederationPushQuarantined)

			binding, err = spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			require.Greater(t, binding.RelayConfig.ResetEpoch, epochBefore, "spoke must advance to the new root reset epoch")

			// Pending push stats still count the held task across the new epoch, and
			// leaving/detaching is refused while held work remains unacknowledged.
			pendingCount, _, err := spoke.Store.PendingFederationPushStats(ctx, spoke.Project.ID, spoke.Store.InstanceUID(), 0)
			require.NoError(t, err)
			require.GreaterOrEqual(t, pendingCount, int64(1), "held task must remain counted in pending push stats after reset")

			_, err = spoke.Store.LeaveFederationReplica(ctx, spoke.Project.ID)
			require.Error(t, err, "detach must be blocked while a relay push hold exists")

			holds, err := spoke.Store.ActiveRelayPushHolds(ctx, binding.RelayConfig.BindingUID)
			require.NoError(t, err)
			require.Len(t, holds, 1)

			// Lift refusal, retry the hold (restoring compacted local events and
			// re-queuing in the new epoch), and verify convergence to root.
			refuseHeld.Store(false)
			_, err = spoke.Store.RetryFederationQuarantine(ctx, db.RetryFederationQuarantineParams{
				ID: holds[0].QuarantineID, ProjectID: spoke.Project.ID, Actor: "local-owner", Reason: "ready after reset",
			})
			require.NoError(t, err)

			require.NoError(t, federation.SyncFederationOnce(ctx, spoke.Store, binding, cred))
			require.NoError(t, jsonl.Export(ctx, spoke.Store, io.Discard, jsonl.ExportOptions{IncludeDeleted: true}))

			mirrored, err := root.Store.IssueByUID(ctx, heldIssue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, heldIssue.Title, mirrored.Title)
		})
	}
}
