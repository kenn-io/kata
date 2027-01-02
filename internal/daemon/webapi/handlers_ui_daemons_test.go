package webapi_test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

func TestWebDaemonRosterRepositoryLinkingAllowed(t *testing.T) {
	home := t.TempDir()
	d := daemontest.OpenTestDB(t)
	t.Setenv("KATA_HOME", home)
	server := daemontest.StartTestServer(t, httpd.Config{
		DB: d.Db, StartedAt: d.Now, ActiveWebDaemon: "profile",
		WebDaemons: []config.CatalogDaemonConfig{{Name: "profile", Local: true, Home: filepath.Join(home, "profile")}},
	})
	for _, tc := range []struct {
		name, config string
		want         bool
	}{
		{"no active daemon", "", true},
		{"local daemon", "active_daemon = \"local\"\n[[daemon]]\nname = \"local\"\nlocal = true\n", true},
		{"local profile", "active_daemon = \"profile\"\n[[daemon]]\nname = \"profile\"\nlocal = true\nhome = \"/example/profile\"\n", false},
		{"remote daemon", "active_daemon = \"remote\"\n[[daemon]]\nname = \"remote\"\nurl = \"https://example.com\"\n", false},
		{"invalid config", "[", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.config), 0o600))
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/ui/daemons", nil)
			require.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			var roster struct {
				RepositoryLinkingAllowed *bool `json:"repository_linking_allowed"`
			}
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&roster))
			require.NotNil(t, roster.RepositoryLinkingAllowed)
			assert.Equal(t, tc.want, *roster.RepositoryLinkingAllowed)
		})
	}
}

type attachmentDeadlineTransport struct {
	base   http.RoundTripper
	budget chan time.Duration
}

func (t attachmentDeadlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if (r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/attachments")) ||
		(r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/content")) {
		if deadline, ok := r.Context().Deadline(); ok {
			t.budget <- time.Until(deadline)
		}
	}
	return t.base.RoundTrip(r)
}

func TestWebDaemonProxyUploadAllowsBothMaximumTransferLegs(t *testing.T) {
	responses := map[string]any{
		"/api/v1/instance":                           map[string]any{"web_ui_contract_version": api.UISnapshotContractVersion, "web_ui_capabilities": api.UICapabilities{Writable: true, ActorPolicy: "request"}},
		"/api/v1/projects/1/issues/abc4/attachments": map[string]string{"attachment_id": "saved"},
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			assert.Equal(t, "operator", r.URL.Query().Get("actor"))
			assert.Equal(t, "screen.png", r.URL.Query().Get("name"))
			raw, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.Equal(t, "image", string(raw))
		}
		_ = json.NewEncoder(w).Encode(responses[r.URL.Path])
	}))
	defer upstream.Close()
	base := http.DefaultTransport
	budgets := make(chan time.Duration, 1)
	http.DefaultTransport = attachmentDeadlineTransport{base: base, budget: budgets}
	defer func() { http.DefaultTransport = base }()
	d := daemontest.OpenTestDB(t)
	server := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, StartedAt: d.Now, ActiveWebDaemon: "example-remote", WebDaemons: []config.CatalogDaemonConfig{{Name: "example-remote", URL: upstream.URL, AllowInsecure: true}}})
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/projects/1/issues/abc4/attachments?name=screen.png&actor=operator"},
		{http.MethodGet, "/api/v1/projects/1/issues/abc4/attachments/01JB3Z6V2K8M4Q9T1X5W7Y0RNA/content"},
	} {
		t.Run(tc.method, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), tc.method, server.URL+"/api/v1/ui/proxy"+tc.path, strings.NewReader("image"))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/octet-stream")
			// Keep the caller out of the transport being observed.
			resp, err := (&http.Client{Transport: base}).Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Len(t, budgets, 1, "upstream attachment request had no deadline")
			require.GreaterOrEqual(t, <-budgets, 74*time.Minute)
		})
	}
}

func TestWebDaemonRosterIsSanitizedAndReportsHealth(t *testing.T) {
	connected := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/instance", r.URL.Path)
		assert.Equal(t, "Bearer target-token", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"instance_uid":"01J00000000000000000000001","web_ui_contract_version":%q}`,
			api.UISnapshotContractVersion)
	}))
	t.Cleanup(connected.Close)
	var authCalls atomic.Int64
	authRequired := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		authCalls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(authRequired.Close)

	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: connected.Certificate().Raw})
	entries, err := config.ParseDaemonCatalog("config.toml", fmt.Appendf(nil, "[[daemon]]\nname='example-remote'\nurl=%q\ncertificate=%q\ntoken='target-token'\n", connected.URL, cert))
	require.NoError(t, err)
	d := daemontest.OpenTestDB(t)
	server := daemontest.StartTestServer(t, httpd.Config{
		DB: d.Db, StartedAt: d.Now, ActiveWebDaemon: "example-remote",
		WebDaemons: []config.CatalogDaemonConfig{
			{Name: "example-local", Local: true},
			entries.Daemons[0],
			{Name: "example-auth", URL: authRequired.URL, TokenEnv: "EXAMPLE_DAEMON_TOKEN", AllowInsecure: true},
		},
	})

	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/ui/daemons", nil)
	require.NoError(t, reqErr)
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode, string(body))
	assert.NotContains(t, string(body), "target-token")
	assert.NotContains(t, string(body), "EXAMPLE_DAEMON_TOKEN")

	var roster struct {
		Daemons []struct {
			ID      string `json:"id"`
			Local   bool   `json:"local"`
			Default bool   `json:"default"`
			Auth    string `json:"auth"`
			Health  string `json:"health"`
		} `json:"daemons"`
	}
	require.NoError(t, json.Unmarshal(body, &roster))
	require.Len(t, roster.Daemons, 3)
	assert.True(t, roster.Daemons[0].Local, "roster must identify the native local mux rather than infer authority from a URL or name")
	assert.False(t, roster.Daemons[1].Local)
	assert.False(t, roster.Daemons[2].Local)
	assert.Equal(t, "connected", roster.Daemons[0].Health)
	assert.Equal(t, "connected", roster.Daemons[1].Health)
	assert.True(t, roster.Daemons[1].Default)
	assert.Equal(t, "token", roster.Daemons[1].Auth)
	assert.Equal(t, "auth_required", roster.Daemons[2].Health)
	assert.Zero(t, authCalls.Load(), "roster must not probe with an unavailable credential")
}

func TestWebDaemonRosterMappedHubs(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(down.Close)

	for _, tc := range []struct {
		name, active, selected string
		wantIDs, wantHealth    []string
	}{
		{"down hub", "", "", []string{"local"}, []string{"connected"}},
		{"selected down hub", "", "hub", []string{"local", "hub"}, []string{"connected", "down"}},
		{"active down hub", "hub", "", []string{"local", "hub"}, []string{"connected", "down"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := daemontest.OpenTestDB(t)
			server := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, StartedAt: d.Now, WebDaemons: []config.CatalogDaemonConfig{{Name: "local", Local: true}, {Name: "hub", URL: down.URL, AllowInsecure: true}}, WebSyncHubs: []string{"hub"}, ActiveWebDaemon: tc.active})
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/ui/daemons", nil)
			require.NoError(t, err)
			if tc.selected != "" {
				req.Header.Set("X-Kata-Web-Daemon", tc.selected)
			}
			response, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { _ = response.Body.Close() }()
			require.Equal(t, http.StatusOK, response.StatusCode)
			var roster struct {
				Daemons []struct {
					ID      string `json:"id"`
					Health  string `json:"health"`
					Default bool   `json:"default"`
				} `json:"daemons"`
			}
			require.NoError(t, json.NewDecoder(response.Body).Decode(&roster))
			require.Len(t, roster.Daemons, len(tc.wantIDs))
			for i, entry := range roster.Daemons {
				assert.Equal(t, tc.wantIDs[i], entry.ID)
				assert.Equal(t, tc.wantHealth[i], entry.Health)
			}
			if tc.active != "" {
				assert.True(t, roster.Daemons[len(roster.Daemons)-1].Default)
			}
		})
	}
}

func TestWebDaemonRosterCachesUnrelatedTargets(t *testing.T) {
	var otherProbes atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/instance", r.URL.Path)
		assert.Empty(t, r.Header.Get("Authorization"))
		otherProbes.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"web_ui_contract_version":%q}`, api.UISnapshotContractVersion)
	}))
	t.Cleanup(other.Close)
	d := daemontest.OpenTestDB(t)
	server := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, StartedAt: d.Now, WebDaemons: []config.CatalogDaemonConfig{{Name: "other", URL: other.URL, AllowInsecure: true}}})
	for range 2 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/ui/daemons", nil)
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, resp.Body.Close())
	}
	assert.EqualValues(t, 1, otherProbes.Load())
}

func TestWebDaemonRosterReportsTargetsWithoutWebUIContract(t *testing.T) {
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"instance_uid":"01J00000000000000000000001"}`)
	}))
	t.Cleanup(legacy.Close)

	d := daemontest.OpenTestDB(t)
	server := daemontest.StartTestServer(t, httpd.Config{
		DB: d.Db, StartedAt: d.Now,
		WebDaemons: []config.CatalogDaemonConfig{
			{Name: "example-local", Local: true},
			{Name: "example-remote", URL: legacy.URL, AllowInsecure: true},
		},
	})

	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/ui/daemons", nil)
	require.NoError(t, reqErr)
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	var roster struct {
		Daemons []struct {
			Health string `json:"health"`
			Hint   string `json:"hint"`
		} `json:"daemons"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&roster))
	require.Len(t, roster.Daemons, 2)
	assert.Equal(t, "upgrade_required", roster.Daemons[1].Health)
	assert.Equal(t, "daemon does not support the Kata web UI", roster.Daemons[1].Hint)
}

func TestWebDaemonRosterRejectsPreviousSnapshotContract(t *testing.T) {
	previous := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w,
			`{"instance_uid":"01J00000000000000000000001","web_ui_contract_version":"2"}`)
	}))
	t.Cleanup(previous.Close)

	d := daemontest.OpenTestDB(t)
	server := daemontest.StartTestServer(t, httpd.Config{
		DB: d.Db, StartedAt: d.Now,
		WebDaemons: []config.CatalogDaemonConfig{
			{Name: "example-local", Local: true},
			{Name: "example-remote", URL: previous.URL, AllowInsecure: true},
		},
	})

	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/ui/daemons", nil)
	require.NoError(t, reqErr)
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	var roster struct {
		Daemons []struct {
			Health string `json:"health"`
		} `json:"daemons"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&roster))
	require.Len(t, roster.Daemons, 2)
	assert.Equal(t, "upgrade_required", roster.Daemons[1].Health)
}

func TestAnonymousReadonlyRosterHidesConfiguredCredentialTargetsBeforeProbing(t *testing.T) {
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"capabilities":{"writable":true,"updates":"sse","actor_policy":"request"}}`)
	}))
	t.Cleanup(upstream.Close)

	d := daemontest.OpenTestDB(t)
	server := daemontest.StartTestServer(t, httpd.Config{
		DB: d.Db, StartedAt: d.Now, InsecureReadonly: true, ActiveWebDaemon: "example-remote",
		WebDaemons: []config.CatalogDaemonConfig{
			{Name: "example-local", Local: true},
			{Name: "example-remote", URL: upstream.URL, TokenEnv: "EXAMPLE_UNSET_TOKEN", AllowInsecure: true},
		},
	})

	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/ui/daemons", nil)
	require.NoError(t, reqErr)
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	var roster struct {
		Daemons []struct {
			ID      string `json:"id"`
			Default bool   `json:"default"`
		} `json:"daemons"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&roster))
	require.Len(t, roster.Daemons, 1)
	assert.Equal(t, "example-local", roster.Daemons[0].ID)
	assert.True(t, roster.Daemons[0].Default)
	assert.Equal(t, int64(0), calls.Load())

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		server.URL+"/api/v1/ui/proxy/api/v1/ui/snapshot?view=all-open", nil)
	require.NoError(t, err)
	request.Header.Set("X-Kata-Web-Daemon", "example-remote")
	response, err = http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	assert.Equal(t, http.StatusForbidden, response.StatusCode)
	assert.Equal(t, int64(0), calls.Load())
}

func TestWebDaemonProxyPinsTargetAndStripsBrowserCredentials(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "web", r.Header.Get("X-Kata-Surface"))
		assert.Equal(t, "/api/v1/ui/snapshot", r.URL.Path)
		assert.Equal(t, "view=all-open", r.URL.RawQuery)
		assert.Equal(t, "Bearer target-token", r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("Origin"))
		assert.Empty(t, r.Header.Get("Cookie"))
		assert.Empty(t, r.Header.Get("X-Kata-Web-Session"))
		assert.Empty(t, r.Header.Get("X-Kata-CSRF"))
		assert.Empty(t, r.Header.Get("X-Kata-Web-Daemon"))
		assert.Empty(t, r.Header.Get("X-Kata-Actor"))
		assert.Empty(t, r.Header.Get("X-Example-Proxy"))
		assert.Equal(t, "application/json", r.Header.Get("Accept"))
		w.Header().Set("Set-Cookie", "upstream=secret")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"contract_version":%q,"cursor":7,"capabilities":{"attachments":true,"writable":true,"updates":"sse","actor_policy":"request"}}`,
			api.UISnapshotContractVersion)
	}))
	t.Cleanup(upstream.Close)

	d := daemontest.OpenTestDB(t)
	server := daemontest.StartTestServer(t, httpd.Config{
		DB: d.Db, StartedAt: d.Now,
		WebDaemons: []config.CatalogDaemonConfig{{
			Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true,
		}},
	})
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		server.URL+"/api/v1/ui/proxy/api/v1/ui/snapshot?view=all-open", nil)
	require.NoError(t, err)
	request.Header.Set("X-Kata-Web-Daemon", "example-remote")
	request.Header.Set("Authorization", "Bearer browser-token")
	request.Header.Set("Cookie", "kata=browser-cookie")
	request.Header.Set("X-Kata-Web-Session", "browser-session")
	request.Header.Set("X-Kata-CSRF", "browser-csrf")
	request.Header.Set("X-Kata-Actor", "user-a")
	request.Header.Set("X-Example-Proxy", "user-a")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("X-Kata-Surface", "web")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode, string(body))
	assert.JSONEq(t, fmt.Sprintf(`{"contract_version":%q,"cursor":7,"capabilities":{"attachments":true,"writable":true,"updates":"poll","actor_policy":"request"}}`,
		api.UISnapshotContractVersion), string(body))
	assert.Empty(t, response.Header.Get("Set-Cookie"))
}

func TestWebDaemonProxyRestrictsDownstreamOperations(t *testing.T) {
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"web_ui_contract_version": api.UISnapshotContractVersion,
				"web_ui_capabilities": api.UICapabilities{
					Writable: true, Updates: "poll", ActorPolicy: "request",
				},
			})
			return
		}
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)
	d := daemontest.OpenTestDB(t)
	server := daemontest.StartTestServer(t, httpd.Config{
		DB: d.Db, StartedAt: d.Now,
		WebDaemons: []config.CatalogDaemonConfig{{
			Name: "example-remote", URL: upstream.URL, AllowInsecure: true,
		}},
	})

	for _, test := range []struct {
		name   string
		method string
		path   string
		body   string
		want   int
	}{
		{name: "ordinary metadata", path: "/api/v1/projects/7/metadata", body: `{}`, want: http.StatusNoContent},
		{name: "project lookup", path: "/api/v1/projects/resolve", body: `{"name":"example-project"}`, want: http.StatusNoContent},
		{name: "alias lookup", path: "/api/v1/projects/resolve", body: `{"alias":{"identity":"daemon.example/project","kind":"git"}}`, want: http.StatusNoContent},
		{name: "alias attachment", path: "/api/v1/projects/resolve", body: `{"name":"example-project","alias":{"identity":"daemon.example/project","kind":"git"}}`, want: http.StatusForbidden},
		{name: "filesystem project", path: "/api/v1/projects", body: `{"start_path":" "}`, want: http.StatusForbidden},
		{name: "local embeddings setup", path: "/api/v1/embeddings/local", body: `{}`, want: http.StatusForbidden},
		{name: "local embeddings turn off", method: http.MethodDelete, path: "/api/v1/embeddings/local", want: http.StatusForbidden},
		{name: "daemon settings save", method: http.MethodPut, path: "/api/v1/daemon/settings", body: `{}`, want: http.StatusForbidden},
		{name: "federation", path: "/api/v1/federation/replicas", body: `{}`, want: http.StatusForbidden},
		{name: "GitHub import", path: "/api/v1/ui/github-import", body: `{}`, want: http.StatusForbidden},
		{name: "purge", path: "/api/v1/projects/7/actions/purge", body: `{}`, want: http.StatusForbidden},
		{name: "folders", method: http.MethodGet, path: "/api/v1/ui/folders", want: http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			method := test.method
			if method == "" {
				method = http.MethodPost
			}
			request, err := http.NewRequestWithContext(t.Context(), method,
				server.URL+"/api/v1/ui/proxy"+test.path, strings.NewReader(test.body))
			require.NoError(t, err)
			request.Header.Set("X-Kata-Web-Daemon", "example-remote")
			request.Header.Set("Content-Type", "application/json")
			response, err := http.DefaultClient.Do(request)
			require.NoError(t, err)
			_ = response.Body.Close()
			assert.Equal(t, test.want, response.StatusCode)
		})
	}
	assert.Equal(t, int64(3), calls.Load())
}

func TestWebDaemonGatewayAllowsIssueReferenceLookup(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	project, err := d.Db.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue, _, err := d.Db.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "Example issue", Author: "user-a",
	})
	require.NoError(t, err)
	server := daemontest.StartTestServer(t, httpd.Config{
		DB: d.Db, StartedAt: d.Now,
		WebDaemons: []config.CatalogDaemonConfig{{Name: "example-local", Local: true}},
	})

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf(
		"%s/api/v1/ui/proxy/api/v1/ui/issue-reference?project_id=%d&ref=%s", server.URL, project.ID, issue.ShortID,
	), nil)
	require.NoError(t, err)
	request.Header.Set("X-Kata-Web-Daemon", "example-local")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusOK, response.StatusCode)
	var body map[string]any
	require.NoError(t, json.NewDecoder(response.Body).Decode(&body))
	assert.Equal(t, map[string]any{
		"issue": map[string]any{"uid": issue.UID, "project_uid": project.UID},
	}, body)
}

func TestWebDaemonGatewayRejectsDownstreamRosterBeforeProxying(t *testing.T) {
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)
	d := daemontest.OpenTestDB(t)
	server := daemontest.StartTestServer(t, httpd.Config{
		DB: d.Db, StartedAt: d.Now,
		WebDaemons: []config.CatalogDaemonConfig{{
			Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true,
		}},
	})

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		server.URL+"/api/v1/ui/proxy/api/v1/ui/daemons", nil)
	require.NoError(t, err)
	request.Header.Set("X-Kata-Web-Daemon", "example-remote")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()

	assert.Equal(t, http.StatusForbidden, response.StatusCode)
	assert.Equal(t, int64(0), calls.Load())
}

func TestWebDaemonGatewayRejectsDeletedIssueLookupBeforeProxying(t *testing.T) {
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)
	d := daemontest.OpenTestDB(t)
	server := daemontest.StartTestServer(t, httpd.Config{
		DB: d.Db, StartedAt: d.Now,
		WebDaemons: []config.CatalogDaemonConfig{{
			Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true,
		}},
	})

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		server.URL+"/api/v1/ui/proxy/api/v1/projects/7/issues/abc4?include_deleted=true", nil)
	require.NoError(t, err)
	request.Header.Set("X-Kata-Web-Daemon", "example-remote")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()

	assert.Equal(t, http.StatusForbidden, response.StatusCode)
	assert.Equal(t, int64(0), calls.Load())
}

func TestWebDaemonProxyDoesNotMisclassifyUpstreamAuthAsBrowserExpiry(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(upstream.Close)
	d := daemontest.OpenTestDB(t)
	server := daemontest.StartTestServer(t, httpd.Config{
		DB: d.Db, StartedAt: d.Now,
		WebDaemons: []config.CatalogDaemonConfig{{
			Name: "example-remote", URL: upstream.URL, Token: "invalid-token", AllowInsecure: true,
		}},
	})
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		server.URL+"/api/v1/ui/proxy/api/v1/ui/snapshot", nil)
	require.NoError(t, err)
	request.Header.Set("X-Kata-Web-Daemon", "example-remote")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadGateway, response.StatusCode)
	assert.Contains(t, string(body), "daemon_auth_required")
}

func TestWebDaemonProxyRejectsUpstreamRedirects(t *testing.T) {
	var redirectedCalls atomic.Int64
	redirected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectedCalls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(redirected.Close)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", redirected.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	t.Cleanup(upstream.Close)

	d := daemontest.OpenTestDB(t)
	server := daemontest.StartTestServer(t, httpd.Config{
		DB: d.Db, StartedAt: d.Now,
		WebDaemons: []config.CatalogDaemonConfig{{
			Name: "example-remote", URL: upstream.URL, AllowInsecure: true,
		}},
	})
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		server.URL+"/api/v1/ui/proxy/api/v1/projects/resolve",
		strings.NewReader(`{"name":"example-project"}`))
	require.NoError(t, err)
	request.Header.Set("X-Kata-Web-Daemon", "example-remote")
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)

	assert.Equal(t, http.StatusBadGateway, response.StatusCode, string(body))
	assert.Contains(t, string(body), "daemon_redirect_forbidden")
	assert.Equal(t, int64(0), redirectedCalls.Load())
}

func TestWebDaemonProxyDispatchesLocalSelectionInProcess(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	server := daemontest.StartTestServer(t, httpd.Config{
		DB: d.Db, StartedAt: d.Now,
		WebDaemons: []config.CatalogDaemonConfig{{Name: "example-local", Local: true}},
	})
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		server.URL+"/api/v1/ui/proxy/api/v1/ping", nil)
	require.NoError(t, err)
	request.Header.Set("X-Kata-Web-Daemon", "example-local")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	assert.Equal(t, http.StatusOK, response.StatusCode)
}

func TestLocalProfileGatewayOmitsAndRejectsHomeEntries(t *testing.T) {
	for _, name := range []string{"work", "local"} {
		for _, onlyProfile := range []bool{false, true} {
			t.Run(fmt.Sprint(name, onlyProfile), func(t *testing.T) {
				d := daemontest.OpenTestDB(t)
				entries := []config.CatalogDaemonConfig{{Name: name, Local: true, Home: "/work-home", InstanceUID: "01J00000000000000000000001"}}
				if !onlyProfile {
					entries = append(entries, config.CatalogDaemonConfig{Name: "personal", Local: true})
				}
				server := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, StartedAt: d.Now, ActiveWebDaemon: name, WebDaemons: entries})
				req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/ui/daemons", nil)
				require.NoError(t, reqErr)
				response, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				body, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				assert.NotContains(t, string(body), fmt.Sprintf(`"id":%q`, name))
				assert.NotContains(t, string(body), "/work-home")
				request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/ui/proxy/api/v1/ping", nil)
				require.NoError(t, err)
				request.Header.Set("X-Kata-Web-Daemon", name)
				response, err = http.DefaultClient.Do(request)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				assert.Equal(t, http.StatusBadRequest, response.StatusCode)
				req, reqErr = http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/ui/proxy/api/v1/ping", nil)
				require.NoError(t, reqErr)
				response, err = http.DefaultClient.Do(req)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				assert.Equal(t, http.StatusOK, response.StatusCode)
			})
		}
	}
}

func TestWebDaemonGatewayOmitsUnixTargetsAndKeepsSupportedDefault(t *testing.T) {
	for _, tc := range []struct {
		name, socketName, visibleName, target string
	}{
		{"unix only", "socket", "local", "fallback"},
		{"fallback ID collision", "local", "local-local", "fallback"},
		{"mixed HTTP", "socket", "remote", "http"},
		{"mixed local", "socket", "source", "local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := daemontest.OpenTestDB(t)
			entries := []config.CatalogDaemonConfig{{
				Name: tc.socketName, URL: "unix://" + t.TempDir() + "/api.sock",
			}}
			switch tc.target {
			case "http":
				target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/api/v1/instance":
						_, _ = fmt.Fprintf(w, `{"web_ui_contract_version":%q}`, api.UISnapshotContractVersion)
					case "/api/v1/ping":
						_, _ = io.WriteString(w, `{"ok":true,"service":"kata"}`)
					default:
						http.NotFound(w, r)
					}
				}))
				t.Cleanup(target.Close)
				entries = append(entries, config.CatalogDaemonConfig{Name: tc.visibleName, URL: target.URL})
			case "local":
				entries = append(entries, config.CatalogDaemonConfig{Name: tc.visibleName, Local: true})
			}
			server := daemontest.StartTestServer(t, httpd.Config{
				DB: d.Db, StartedAt: d.Now, ActiveWebDaemon: tc.socketName, WebDaemons: entries,
			})
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/ui/daemons", nil)
			require.NoError(t, err)
			response, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, http.StatusOK, response.StatusCode, string(body))
			var roster struct {
				Daemons []struct {
					ID      string `json:"id"`
					Local   bool   `json:"local"`
					Default bool   `json:"default"`
				} `json:"daemons"`
			}
			require.NoError(t, json.Unmarshal(body, &roster))
			require.Len(t, roster.Daemons, 1)
			assert.Equal(t, tc.visibleName, roster.Daemons[0].ID)
			assert.Equal(t, tc.target != "http", roster.Daemons[0].Local)
			assert.True(t, roster.Daemons[0].Default)

			fetchPing := func(ctx context.Context, target string) (int, []byte) {
				t.Helper()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/ui/proxy/api/v1/ping", nil)
				require.NoError(t, err)
				if target != "" {
					req.Header.Set("X-Kata-Web-Daemon", target)
				}
				response, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				body, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				return response.StatusCode, body
			}
			status, body := fetchPing(t.Context(), "")
			require.Equal(t, http.StatusOK, status, string(body))
			var ping struct {
				OK bool `json:"ok"`
			}
			require.NoError(t, json.Unmarshal(body, &ping))
			assert.True(t, ping.OK)
			status, body = fetchPing(t.Context(), tc.socketName)
			daemontest.AssertAPIError(t, status, body, http.StatusBadRequest, "unknown_daemon")
		})
	}
}
