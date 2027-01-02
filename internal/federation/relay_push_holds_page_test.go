package federation_test

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/jsonl"
)

// recordRelayAcceptBatches wraps root's HTTP handler to record every event batch
// posted to /federation/relay:accept.
func recordRelayAcceptBatches(t *testing.T, root *federationtest.RelayMatrixNode) (*httptest.Server, *[][]db.RelayEnvelope, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	var batches [][]db.RelayEnvelope
	handler := root.HTTP.Config.Handler
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/federation/relay:accept") {
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var batch db.RelayBatch
			if json.Unmarshal(raw, &batch) == nil && batch.Stream == db.RelayStreamEvent && len(batch.Envelopes) > 0 {
				mu.Lock()
				batches = append(batches, batch.Envelopes)
				mu.Unlock()
			}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)
	return proxy, &batches, &mu
}

func assertCloseReopenNotSplit(t *testing.T, batches [][]db.RelayEnvelope, issueUID string) {
	t.Helper()
	seenClose, seenReopen := false, false
	for _, envs := range batches {
		batchClose, batchReopen := false, false
		for _, env := range envs {
			src, err := db.DecodeRelaySourceEvent(env.Body)
			require.NoError(t, err)
			if src.IssueUID == nil || *src.IssueUID != issueUID {
				continue
			}
			switch src.Type {
			case "issue.closed":
				batchClose = true
			case "issue.reopened":
				batchReopen = true
			}
		}
		if batchClose || batchReopen {
			require.Equal(t, batchClose, batchReopen, "issue.closed and issue.reopened for %s must arrive in the same relay:accept batch", issueUID)
			seenClose = seenClose || batchClose
			seenReopen = seenReopen || batchReopen
		}
	}
	require.True(t, seenClose && seenReopen, "expected close+reopen batch for %s", issueUID)
}

// A close/reopen span that crosses the per-page batch limit stays atomic in one
// relay:accept batch, AND an immediate full JSONL backup succeeds with valid
// relay cursor records (acknowledged_through <= emitted_through).
func TestRelayPushHoldCrossPageSingleTaskSpanStaysAtomic(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)

			// Seed issue on spoke and sync cleanly first.
			issue, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Recurring task", Author: spoke.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// Produce [close(issue), healthy1, reopen(issue)] across a 2-envelope page boundary.
			_, _, _, err = spoke.Store.CloseIssue(ctx, issue.ID, "done", spoke.Account, "cycle complete", nil)
			require.NoError(t, err)
			healthy, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Healthy between close and reopen", Author: spoke.Account,
			})
			require.NoError(t, err)
			_, _, _, err = spoke.Store.ReopenIssue(ctx, issue.ID, spoke.Account)
			require.NoError(t, err)

			proxy, batches, mu := recordRelayAcceptBatches(t, root)
			cred := spoke.Credential
			cred.HubURL = proxy.URL

			t.Cleanup(federation.SetRelaySyncTurnBudgetForTest(8, 2))
			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke.Store, binding, cred))

			// Regression: full backup right after cross-page close/reopen sync must
			// never fail with invalid relay cursor record (acknowledged_through > emitted_through).
			require.NoError(t, jsonl.Export(ctx, spoke.Store, io.Discard, jsonl.ExportOptions{IncludeDeleted: true}))

			mu.Lock()
			snapshot := append([][]db.RelayEnvelope(nil), (*batches)...)
			mu.Unlock()
			assertCloseReopenNotSplit(t, snapshot, issue.UID)

			hubIssue, err := root.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "open", hubIssue.Status)
			hubHealthy, err := root.Store.IssueByUID(ctx, healthy.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, healthy.Title, hubHealthy.Title)
		})
	}
}

// When an interleaved close/reopen span exceeds the hub's single-batch envelope
// limit, normal sync defers that task group to the outbox tail so inner healthy
// tasks send first and the close/reopen pair then sends atomically, followed by
// a valid full backup.
func TestRelayPushHoldCrossPageProtocolLimitDefersToTail(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)

			recIssue, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Deferred recurring task", Author: spoke.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// 5 envelopes: [close(rec), h1, h2, h3, reopen(rec)] > maxAccept(4).
			_, _, _, err = spoke.Store.CloseIssue(ctx, recIssue.ID, "done", spoke.Account, "done", nil)
			require.NoError(t, err)
			var healthyUIDs []string
			for _, title := range []string{"Inner healthy 1", "Inner healthy 2", "Inner healthy 3"} {
				h, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: spoke.Project.ID, Title: title, Author: spoke.Account,
				})
				require.NoError(t, err)
				healthyUIDs = append(healthyUIDs, h.UID)
			}
			_, _, _, err = spoke.Store.ReopenIssue(ctx, recIssue.ID, spoke.Account)
			require.NoError(t, err)

			proxy, batches, mu := recordRelayAcceptBatches(t, root)
			cred := spoke.Credential
			cred.HubURL = proxy.URL

			t.Cleanup(federation.SetRelayMaxAcceptEnvelopesForTest(4))
			t.Cleanup(federation.SetRelaySyncTurnBudgetForTest(8, 4))

			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke.Store, binding, cred))
			require.NoError(t, jsonl.Export(ctx, spoke.Store, io.Discard, jsonl.ExportOptions{IncludeDeleted: true}))

			mu.Lock()
			snapshot := append([][]db.RelayEnvelope(nil), (*batches)...)
			mu.Unlock()
			assertCloseReopenNotSplit(t, snapshot, recIssue.UID)

			hubRec, err := root.Store.IssueByUID(ctx, recIssue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "open", hubRec.Status)
			for _, hUID := range healthyUIDs {
				_, err := root.Store.IssueByUID(ctx, hUID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
		})
	}
}

// With >= 3 task groups where a close/reopen span crosses the interactive claim
// cutoff (WithFederationPushThrough), the claim push stops safely with an error
// rather than deferring or silently skipping required pre-cutoff changes. A
// subsequent normal sync converges cleanly and preserves valid backup state.
func TestRelayPushHoldClaimCutoffWithThreeTaskGroupsStopsSafely(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)

			recIssue, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Span group task", Author: spoke.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// 3+ task groups: [g1, close(rec), g2, g3(cutoff), reopen(rec)].
			g1, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Group 1", Author: spoke.Account,
			})
			require.NoError(t, err)
			_, _, _, err = spoke.Store.CloseIssue(ctx, recIssue.ID, "done", spoke.Account, "closed before cutoff", nil)
			require.NoError(t, err)
			g2, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Group 2", Author: spoke.Account,
			})
			require.NoError(t, err)
			g3, cutoffEvent, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Group 3 at cutoff", Author: spoke.Account,
			})
			require.NoError(t, err)
			_, _, _, err = spoke.Store.ReopenIssue(ctx, recIssue.ID, spoke.Account)
			require.NoError(t, err)

			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)

			// Claim cutoff falls inside [close(rec) .. reopen(rec)]: must refuse cleanly.
			err = federation.SyncFederationOnce(db.WithFederationPushThrough(ctx, cutoffEvent.ID), spoke.Store, binding, spoke.Credential)
			require.Error(t, err)
			require.ErrorContains(t, err, "claim push stopped safely")

			// None of the post-cutoff work leaked and no false quarantine was created.
			activeQ, err := spoke.Store.ActiveFederationQuarantinesByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			require.Empty(t, activeQ)

			// Normal sync afterwards delivers everything atomically and keeps backups valid.
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential))
			require.NoError(t, jsonl.Export(ctx, spoke.Store, io.Discard, jsonl.ExportOptions{IncludeDeleted: true}))

			for _, u := range []string{g1.UID, g2.UID, g3.UID, recIssue.UID} {
				_, err := root.Store.IssueByUID(ctx, u, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
		})
	}
}

// When the hub commits a relay:accept batch but the HTTP response is lost, a
// subsequent claim-cutoff sync reconciles the hub's accepted cursor first so no
// false quarantine or cursor invariant violation occurs.
func TestRelayPushHoldLostAckClaimCutoffReconcilesCleanly(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)

			first, firstEv, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "First task (lost ack)", Author: spoke.Account,
			})
			require.NoError(t, err)
			second, secondEv, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Second task", Author: spoke.Account,
			})
			require.NoError(t, err)

			var dropOnce atomic.Bool
			dropOnce.Store(true)
			handler := root.HTTP.Config.Handler
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/federation/relay:accept") && dropOnce.CompareAndSwap(true, false) {
					// Forward to hub so it commits, then discard response and return 502.
					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, r)
					require.Equal(t, http.StatusOK, rec.Code)
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)

			cred := spoke.Credential
			cred.HubURL = proxy.URL
			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)

			// First sync pushes firstEv through claim cutoff; hub commits, response drops.
			err = federation.SyncFederationOnce(db.WithFederationPushThrough(ctx, firstEv.ID), spoke.Store, binding, cred)
			require.Error(t, err)

			// Next claim-cutoff sync reconciles the lost ACK cleanly and sends secondEv.
			require.NoError(t, federation.SyncFederationOnce(db.WithFederationPushThrough(ctx, secondEv.ID), spoke.Store, binding, cred))
			require.NoError(t, jsonl.Export(ctx, spoke.Store, io.Discard, jsonl.ExportOptions{IncludeDeleted: true}))

			activeQ, err := spoke.Store.ActiveFederationQuarantinesByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			require.Empty(t, activeQ)
			for _, u := range []string{first.UID, second.UID} {
				_, err := root.Store.IssueByUID(ctx, u, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
		})
	}
}
