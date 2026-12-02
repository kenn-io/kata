package daemon_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
)

func TestClaimGatePostgresGatewayFallback(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	for _, status := range []int{429, 500, 502, 504} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			dsn, cleanup := pgstoretest.NewDatabase(t, t.Context())
			t.Cleanup(cleanup)
			store, err := pgstore.Open(t.Context(), dsn)
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			project, err := store.CreateProject(t.Context(), "claim-project")
			require.NoError(t, err)
			issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "test issue", Author: "tester"})
			require.NoError(t, err)
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
			t.Cleanup(hub.Close)
			_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: 99, HubProjectUID: project.UID, PushEnabled: true, Actor: "agent", Enabled: true})
			require.NoError(t, err)
			require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: 99, Token: "test-token", Capabilities: "claim", Actor: "agent"}))
			server := daemon.NewServer(daemon.ServerConfig{DB: store, StartedAt: time.Now().UTC()})
			t.Cleanup(func() { _ = server.Close() })
			httpServer := httptest.NewServer(server.Handler())
			t.Cleanup(httpServer.Close)
			path := httpServer.URL + issuePathRef(project.ID, issue.ShortID, "")
			request := func() *http.Response {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, path, strings.NewReader(`{"actor":"agent","title":"updated"}`))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				resp, err := http.DefaultClient.Do(req) //nolint:gosec // loopback fixture
				require.NoError(t, err)
				return resp
			}
			resp := request()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.NoError(t, resp.Body.Close())
			_, err = store.AcquireClaim(t.Context(), db.AcquireClaimParams{ProjectID: project.ID, IssueRef: issue.UID, Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "other"}, ClaimKind: "hard", Now: time.Now().UTC()})
			require.NoError(t, err)
			resp = request()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			assertAPIError(t, resp.StatusCode, body, http.StatusConflict, "claim_denied")
		})
	}
}
