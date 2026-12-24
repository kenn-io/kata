package daemon_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/testenv"
)

const configureSigningPath = "/api/v1/federation/replicas/01HZNQ7VFPK1XGD8R5MABCD4EX/actions/configure-signing"

func TestConfigureFederationSigningUsesDaemonStore(t *testing.T) {
	for _, source := range []string{"env", "file", "home file"} {
		t.Run(source, func(t *testing.T) {
			credentials := daemontest.NewReplicaCredentialStore()
			current := config.FederationCredential{
				HubURL: "https://old-hub.example/mount", HubProjectID: 42,
				Token: "enrollment-secret", Actor: "example-actor", ManagedByConfig: true,
				HubCatalog: "hub-daemon", Signing: &signingpolicy.Source{KeyID: "retired-key"},
			}
			credentials.Put(daemontest.ReplicaHubProjectUID, current)
			env := testenv.New(t, func(cfg *httpd.Config) { cfg.FederationCredentials = credentials })
			body := map[string]any{"key_id": "key-a"}
			selected := signingpolicy.Source{KeyID: "key-a", HubURL: current.HubURL}
			switch source {
			case "env":
				t.Setenv("TEST_DAEMON_SIGNING_KEY", strings.Repeat("k", 64))
				body["key_env"] = "TEST_DAEMON_SIGNING_KEY"
				selected.KeyEnv = "TEST_DAEMON_SIGNING_KEY"
			case "file", "home file":
				dir := t.TempDir()
				require.NoError(t, os.Chmod(dir, 0o700)) //nolint:gosec // G302: a directory needs its execute bit
				keyPath := filepath.Join(dir, "signing.key")
				require.NoError(t, atomicfile.WriteFile(keyPath, []byte(strings.Repeat("k", 64)), atomicfile.WithPrivate()))
				if source == "home file" {
					t.Setenv("HOME", dir)
					t.Setenv("USERPROFILE", dir)
					keyPath = "~/signing.key"
				}
				body["key_file"] = keyPath
				body["hub_url"] = "https://HUB.EXAMPLE:443/new-mount"
				selected.KeyFile, selected.HubURL = keyPath, "https://hub.example/new-mount"
			}
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, configureSigningPath, body, nil)
			require.Equal(t, http.StatusNoContent, resp.StatusCode, "%s", raw)
			got, found, err := credentials.FederationCredential(t.Context(), daemontest.ReplicaHubProjectUID)
			require.NoError(t, err)
			require.True(t, found)
			current.Signing = &selected
			require.Equal(t, current, got)
			require.Equal(t, 1, credentials.ReplaceCalls)
		})
	}
}

func TestConfigureFederationSigningRejectsInvalidSourceAndInactiveCredentials(t *testing.T) {
	for _, tc := range []struct {
		name             string
		body             map[string]any
		missing, leaving bool
		want             int
	}{
		{name: "source unavailable", body: map[string]any{"key_id": "key-a", "key_env": "TEST_MISSING_SIGNING_KEY"}, want: http.StatusBadRequest},
		{name: "relative file", body: map[string]any{"key_id": "key-a", "key_file": "signing.key"}, want: http.StatusBadRequest},
		{name: "missing credential", missing: true, want: http.StatusNotFound},
		{name: "leave pending", leaving: true, want: http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_MISSING_SIGNING_KEY", "")
			if tc.name == "relative file" {
				t.Chdir(t.TempDir())
				require.NoError(t, os.Chmod(".", 0o700)) //nolint:gosec // G302: a directory needs its execute bit
				require.NoError(t, atomicfile.WriteFile("signing.key", []byte(strings.Repeat("k", 64)), atomicfile.WithPrivate()))
			}
			credentials := daemontest.NewReplicaCredentialStore()
			current := config.FederationCredential{HubURL: "https://hub.example", Token: "keep-token", LeavePending: tc.leaving}
			if !tc.missing {
				credentials.Put(daemontest.ReplicaHubProjectUID, current)
			}
			env := testenv.New(t, func(cfg *httpd.Config) { cfg.FederationCredentials = credentials })
			body := tc.body
			if body == nil {
				body = map[string]any{"key_id": "key-a", "key_env": "TEST_MISSING_SIGNING_KEY"}
			}
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, configureSigningPath, body, nil)
			require.Equal(t, tc.want, resp.StatusCode, "%s", raw)
			got, _, err := credentials.FederationCredential(t.Context(), daemontest.ReplicaHubProjectUID)
			require.NoError(t, err)
			if !tc.missing {
				require.Equal(t, current, got)
			}
			require.Zero(t, credentials.ReplaceCalls)
		})
	}
}

func TestConfigureFederationSigningRequiresOwnerAuthority(t *testing.T) {
	for _, tc := range []struct {
		name, token string
		identity    bool
		want        int
	}{
		{name: "local owner", want: http.StatusNoContent},
		{name: "static admin", token: "admin-token", want: http.StatusNoContent},
		{name: "bootstrap admin", token: "admin-token", identity: true, want: http.StatusNoContent},
		{name: "user token", token: "user-token", identity: true, want: http.StatusForbidden},
		{name: "missing bearer", token: "", identity: true, want: http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_DAEMON_SIGNING_KEY", strings.Repeat("k", 64))
			credentials := daemontest.NewReplicaCredentialStore()
			credentials.Put(daemontest.ReplicaHubProjectUID, config.FederationCredential{HubURL: "https://hub.example", Token: "keep-token"})
			env := testenv.New(t, func(cfg *httpd.Config) {
				cfg.FederationCredentials = credentials
				if tc.name != "local owner" {
					cfg.Auth.Token = "admin-token"
				}
				cfg.Auth.RequireTokenIdentity = tc.identity
			})
			if tc.identity {
				_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "user-token", Actor: "example-actor", AdminActor: db.BootstrapActor})
				require.NoError(t, err)
			}
			headers := map[string]string{}
			if tc.token != "" {
				headers = daemontest.Bearer(tc.token)
			}
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, configureSigningPath,
				map[string]any{"key_id": "key-a", "key_env": "TEST_DAEMON_SIGNING_KEY"}, headers)
			require.Equal(t, tc.want, resp.StatusCode, "%s", raw)
			if tc.want != http.StatusNoContent {
				require.Zero(t, credentials.ReplaceCalls)
			}
		})
	}
}

// Contract: selecting daemon-held signing secrets during replica creation
// requires the same owner authority as configure-signing, before the daemon
// reveals whether a referenced source exists.
func TestCreateFederationReplicaSigningReferencesRequireOwnerAuthority(t *testing.T) {
	t.Setenv("TEST_PRESENT_SIGNING_KEY", strings.Repeat("k", 64))
	t.Setenv("TEST_ABSENT_SIGNING_KEY", "")
	for _, tc := range []struct {
		name    string
		headers map[string]string
		setup   func(*httpd.Config)
	}{
		{
			name:    "identity user token",
			headers: daemontest.Bearer("user-token"),
			setup: func(cfg *httpd.Config) {
				cfg.Auth.Token = "admin-token"
				cfg.Auth.RequireTokenIdentity = true
			},
		},
		{
			name: "unauthenticated private-network writer",
			setup: func(cfg *httpd.Config) {
				cfg.Auth.AllowUnauthenticatedPrivateNetworkWrites = true
			},
		},
	} {
		for _, keyEnv := range []string{"TEST_PRESENT_SIGNING_KEY", "TEST_ABSENT_SIGNING_KEY"} {
			t.Run(tc.name+"/"+keyEnv, func(t *testing.T) {
				credentials := daemontest.NewReplicaCredentialStore()
				env := testenv.New(t, func(cfg *httpd.Config) {
					cfg.FederationCredentials = credentials
					tc.setup(cfg)
				})
				if tc.headers != nil {
					_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
						PlaintextToken: "user-token", Actor: "example-actor", AdminActor: db.BootstrapActor,
					})
					require.NoError(t, err)
				}
				resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
					"hub_url": "https://hub.example", "hub_project_id": 42,
					"hub_project_uid": daemontest.ReplicaHubProjectUID, "project_name": "spoke-project",
					"replay_horizon_event_id": 1, "token": "enrollment-secret",
					"signing_key_id": "key-a", "signing_key_env": keyEnv,
				}, tc.headers)
				daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusNotFound, "not_found")
				require.Zero(t, credentials.StoreCalls)
			})
		}
	}
}

func TestConfigureFederationSigningRejectsBrowserAuthority(t *testing.T) {
	credentials := daemontest.NewReplicaCredentialStore()
	current := config.FederationCredential{HubURL: "https://hub.example", Token: "keep-token"}
	credentials.Put(daemontest.ReplicaHubProjectUID, current)
	d := openTestDB(t)
	manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{
		Origin: "http://127.0.0.1:27123", InstanceID: "exampleinstance", Writable: true,
	})
	require.NoError(t, err)
	server := daemon.NewServer(httpd.Config{
		DB: d.db, StartedAt: d.now, WebSessions: manager, FederationCredentials: credentials,
	})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	handler, err := server.HandlerFor(httpd.ListenerPolicy{
		Kind: httpd.ListenerBrowser, Origin: manager.Origin(), RequireBrowserSession: true,
	})
	require.NoError(t, err)
	for _, kind := range []httpd.PrincipalKind{httpd.PrincipalWebLocal, httpd.PrincipalStaticToken} {
		t.Run(string(kind), func(t *testing.T) {
			issued, err := manager.IssueSession(httpd.Principal{Kind: kind}, "/kata")
			require.NoError(t, err)
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, manager.Origin()+configureSigningPath,
				strings.NewReader(`{"key_id":"key-a","key_env":"TEST_DAEMON_SIGNING_KEY"}`))
			request.Header.Set("Origin", manager.Origin())
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("X-Kata-Web-Session", issued.Session)
			request.Header.Set("X-Kata-CSRF", issued.CSRF)
			request.AddCookie(manager.Cookie(issued.Cookie))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			require.Equal(t, http.StatusForbidden, response.Code, "%s", response.Body.String())
			require.Zero(t, credentials.ReplaceCalls)
		})
	}
}
