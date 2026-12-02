package federation_test

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
)

func TestRelayPendingPushCountsLeafEdits(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := newRecoveryRoot(t, backend)
			upper := newRelayMatrixNode(t, backend, "upper-member")
			relay := newRelayMatrixNode(t, backend, "relay-member")
			leaf := newRelayMatrixNode(t, backend, "leaf-member")
			sibling := newRelayMatrixNode(t, backend, "sibling-member")
			enrollRelayMatrixReplica(t, root, upper, "upper", true)
			syncRelayMatrixNode(t, upper)
			enrollRelayMatrixReplica(t, upper, relay, "relay", true)
			syncRelayMatrixNode(t, relay)
			enrollRelayMatrixReplica(t, relay, leaf, "leaf", false)
			syncRelayMatrixNode(t, leaf)
			enrollRelayMatrixReplica(t, upper, sibling, "sibling", false)
			syncRelayMatrixNode(t, sibling)

			pending := func(want int64) {
				t.Helper()
				status, raw := relayMatrixRequest(t, relay, http.MethodGet, "/api/v1/federation/status", "bootstrap-test-token", nil)
				require.Equal(t, http.StatusOK, status, string(raw))
				var body api.FederationStatusBody
				require.NoError(t, json.Unmarshal(raw, &body))
				require.Len(t, body.Statuses, 1)
				require.Equal(t, want, body.Statuses[0].PendingPushCount)
			}

			createRootIssue(t, root, "Root issue")
			syncRelayMatrixNode(t, upper)
			syncRelayMatrixNode(t, relay)
			pending(0)
			siblingIssue, _, err := sibling.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: sibling.project.ID, Title: "Sibling issue", Author: sibling.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, sibling)
			syncRelayMatrixNode(t, relay)
			_, err = relay.store.IssueByUID(t.Context(), siblingIssue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			pending(0)

			issue, _, err := leaf.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: leaf.project.ID, Title: "Leaf issue", Author: leaf.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, leaf)
			_, err = root.store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
			pending(1)

			syncRelayMatrixNode(t, relay)
			binding, err := relay.store.FederationBindingByProject(t.Context(), relay.project.ID)
			require.NoError(t, err)
			deliveries, err := relay.store.PendingRelayDeliveries(t.Context(), binding.RelayConfig.BindingUID, db.RelayStreamEvent, 100)
			require.NoError(t, err)
			require.Empty(t, deliveries)
			pending(1)

			syncRelayMatrixNode(t, upper)
			syncRelayMatrixNode(t, relay)
			_, err = root.store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			pending(0)

			rejected, _, err := leaf.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: leaf.project.ID, Title: "Rejected issue", Author: leaf.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, leaf)
			syncRelayMatrixNode(t, relay)
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/relay:accept") {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"status":400,"error":{"code":"relay_invalid","message":"recipient upgrade pending"}}`))
					return
				}
				root.http.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)
			upperBinding, err := upper.store.FederationBindingByProject(t.Context(), upper.project.ID)
			require.NoError(t, err)
			credential := upper.credential
			credential.HubURL = proxy.URL
			require.Error(t, federation.SyncFederationOnce(t.Context(), upper.store, upperBinding, credential))
			quarantines, err := upper.store.ActiveFederationQuarantinesByProject(t.Context(), upper.project.ID)
			require.NoError(t, err)
			require.Len(t, quarantines, 1)
			_, err = root.store.IssueByUID(t.Context(), rejected.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
			syncRelayMatrixNode(t, relay)
			pending(1)
		})
	}
}
