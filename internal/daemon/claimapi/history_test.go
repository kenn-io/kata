package claimapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/testfix"
)

// A refusal of a soft-deleted issue's history read answers issue_not_found,
// including federation refusals, so a caller restore would refuse cannot tell
// the issue exists. A hub error forwarded with its status is a fault, not a
// refusal, and keeps that status and code.
func TestRequireDeletedHistoryAccessMapsRefusalsToNotFoundAndKeepsHubErrors(t *testing.T) {
	tests := []struct {
		name       string
		hubStatus  int // zero: spoke with push disabled, no hub involved
		wantStatus int
		wantCode   string
	}{
		{name: "federated read only is refused", wantStatus: http.StatusNotFound, wantCode: "issue_not_found"},
		{name: "hub rate limit keeps its status", hubStatus: http.StatusTooManyRequests, wantStatus: http.StatusTooManyRequests, wantCode: "server_busy"},
		{name: "hub claim refusal keeps its status", hubStatus: http.StatusConflict, wantStatus: http.StatusConflict, wantCode: "hub_claim_failed"},
		{name: "hub unauthorized reports a rejected hub credential", hubStatus: http.StatusUnauthorized, wantStatus: http.StatusBadGateway, wantCode: "hub_credential_rejected"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			ctx = context.WithValue(ctx, httpd.HubBusyKey{}, true)
			store := testfix.OpenStore(t)
			project, issue := daemontest.CreateClaimGateHelperIssue(t, store)
			if tt.hubStatus == 0 {
				daemontest.EnableClaimGateHelperSpokeWithPush(t, store, project, "http://127.0.0.1:1", 99, false)
			} else {
				hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					code := "hub_rejected"
					if tt.hubStatus == http.StatusTooManyRequests {
						code = "admission_limited"
					}
					api.WriteEnvelope(w, tt.hubStatus, code, "hub rejected claim status")
				}))
				t.Cleanup(hub.Close)
				daemontest.EnableClaimGateHelperSpoke(t, store, project, hub.URL, 99)
			}

			err := requireDeletedHistoryAccess(ctx, httpd.Config{DB: store}, project.ID, issue, "agent")

			daemontest.AssertClaimGateHelperAPIError(t, err, tt.wantStatus, tt.wantCode)
		})
	}
}
