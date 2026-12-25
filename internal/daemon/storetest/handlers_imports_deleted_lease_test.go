package storetest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// A spoke keeps a copy of a lease that another person held on an issue that is
// now deleted. The hub knows whether the lease is still held.
func TestImportDeletedIssueAsksHubForLease(t *testing.T) {
	notFound := func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "issue_not_found", "message": "issue not found"}})
	}
	for name, open := range importParentBackends() {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				cached bool
				hub    func(http.ResponseWriter, api.IssueClaimOut)
				want   int
			}{
				{"released", true, func(w http.ResponseWriter, _ api.IssueClaimOut) {
					_ = json.NewEncoder(w).Encode(api.ClaimStatusBody{HubNow: time.Now().UTC()})
				}, http.StatusOK},
				{"still held", false, func(w http.ResponseWriter, claim api.IssueClaimOut) {
					_ = json.NewEncoder(w).Encode(api.ClaimStatusBody{Held: true, Claim: &claim, HubNow: time.Now().UTC(),
						Holder: api.ClaimPrincipalOut{Holder: claim.Holder, HolderInstanceUID: claim.HolderInstanceUID}})
				}, http.StatusConflict},
				// Hubs up to 0.28.0 do not know the lease of a deleted issue.
				{"older hub, held", true, func(w http.ResponseWriter, _ api.IssueClaimOut) { notFound(w) }, http.StatusConflict},
				{"older hub, free", false, func(w http.ResponseWriter, _ api.IssueClaimOut) { notFound(w) }, http.StatusOK},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx := t.Context()
					t.Setenv("KATA_HOME", t.TempDir())
					backend := open(t)
					path := fmt.Sprintf("/api/v1/projects/%d/imports", backend.project)
					item := daemontest.ImportEndpointItem(map[string]any{"external_id": "one"})
					items := map[string]any{"actor": "importer", "source": "beads", "items": []map[string]any{item}}
					status, body := backend.post(t, path, items)
					require.Equal(t, http.StatusOK, status, "%s", body)
					mapping, err := backend.store.ImportMappingBySource(ctx, backend.project, "beads", "issue", "one")
					require.NoError(t, err)
					issue, err := backend.store.IssueByID(ctx, *mapping.IssueID)
					require.NoError(t, err)

					claimUID, err := uid.New()
					require.NoError(t, err)
					peer, err := uid.New()
					require.NoError(t, err)
					now := time.Now().UTC()
					claim := api.IssueClaimOut{ClaimUID: claimUID, IssueUID: issue.UID, Holder: "other", HolderInstanceUID: peer, ClaimKind: "hard", AcquiredAt: now, UpdatedAt: now, Revision: 1}
					hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { tc.hub(w, claim) }))
					t.Cleanup(hub.Close)
					project, err := backend.store.ProjectByID(ctx, backend.project)
					require.NoError(t, err)
					_, err = backend.store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke,
						HubURL: hub.URL, HubProjectID: 99, HubProjectUID: project.UID, PushEnabled: true, Actor: "importer", Enabled: true})
					require.NoError(t, err)
					require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
						HubURL: hub.URL, HubProjectID: 99, Token: "spoke-token", Capabilities: "pull,push,claim", Actor: "importer"}))
					if tc.cached {
						require.NoError(t, backend.store.ApplyClaimStatus(ctx, project.ID, issue.UID, db.ClaimStatus{Held: true,
							Holder: db.ClaimPrincipal{HolderInstanceUID: peer, Holder: "other"},
							Claim:  &db.IssueClaim{ClaimUID: claimUID, IssueUID: issue.UID, Holder: "other", HolderInstanceUID: peer, ClaimKind: "hard", AcquiredAt: now, UpdatedAt: now, Revision: 1}}))
					}
					// The hub has every event, so "not found" cannot mean that it still waits for them.
					latest, err := backend.store.MaxEventID(ctx)
					require.NoError(t, err)
					require.NoError(t, backend.store.AdvanceFederationPushCursor(ctx, project.ID, latest))
					deleted, _, _, err := backend.store.SoftDeleteIssue(ctx, issue.ID, "other", "")
					require.NoError(t, err)

					item["title"], item["updated_at"] = "Edited", deleted.UpdatedAt.Add(time.Hour).Format(time.RFC3339)
					status, body = backend.post(t, path, items)
					require.Equal(t, tc.want, status, "%s", body)
				})
			}
		})
	}
}
