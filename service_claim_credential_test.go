package kata

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

func TestServiceClaimUsesScopedSupplementalCredential(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	var proof map[string]string
	var received bool
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			MoveSourceTokens map[string]string `json:"move_source_tokens"`
			Events           []json.RawMessage `json:"events"`
		}
		if r.Method == http.MethodPost && json.NewDecoder(r.Body).Decode(&body) == nil && len(body.Events) > 0 {
			received = true
			proof = body.MoveSourceTokens
		}
		http.Error(w, "synthetic ingest refusal", http.StatusServiceUnavailable)
	}))
	t.Cleanup(hub.Close)
	ctx := t.Context()
	credentials := newServiceFederationCredentialStore()
	service, err := New(ctx, Config{DSN: filepath.Join(t.TempDir(), "service.db"), Auth: AuthConfig{TrustCallerAuthentication: true}, FederationCredentials: credentials})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	source, err := service.workers.Store.CreateProject(ctx, "source-project")
	require.NoError(t, err)
	target, err := service.workers.Store.CreateProject(ctx, "target-project")
	require.NoError(t, err)
	for i, p := range []db.Project{source, target} {
		_, err = service.workers.Store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: int64(i + 1), HubProjectUID: p.UID, Actor: "tester", Enabled: true, PushEnabled: true, ReplayHorizonEventID: 1})
		require.NoError(t, err)
		token := "synthetic-service-target-round6"
		if i == 0 {
			token = "synthetic-service-source-round6"
		}
		require.NoError(t, credentials.StoreFederationCredential(ctx, p.UID, FederationCredential{HubURL: hub.URL, HubProjectID: int64(i + 1), Token: token, Actor: "tester", Capabilities: "claim,push"}))
	}
	require.NoError(t, config.WriteFederationCredential(source.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: 1, Token: "synthetic-file-source-round6", Actor: "tester", Capabilities: "claim,push"}))
	issue, _, err := service.workers.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: target.ID, Title: "fresh target", Author: "tester"})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/claim", target.ID, issue.ShortID), bytes.NewBufferString(`{"actor":"tester","if_unowned":true,"ttl_seconds":120}`))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	service.Handler().ServeHTTP(response, req)
	require.True(t, received, "claim must reach synthetic hub ingest; response %d: %s", response.Code, response.Body.String())
	require.Equal(t, "synthetic-service-source-round6", proof[source.UID], "supplemental same-origin proof must use the configured service store")
}
