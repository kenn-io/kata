package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func TestBrowserAttachmentRequestsMapRemoteAuthenticationFailure(t *testing.T) {
	store := testfix.OpenStore(t)
	project, err := store.CreateProject(t.Context(), "attachments")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "example", Author: "operator"})
	require.NoError(t, err)
	const origin = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	_, err = store.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "operator", Patch: map[string]jsontext.Value{"attachment.file": []byte(`{"name":"file.pdf","media_type":"application/pdf","size":7,"docbank_version":"6f1c2e8a-2222-4222-8222-222222222222","origin":"` + origin + `"}`)}})
	require.NoError(t, err)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			_, _ = fmt.Fprintf(w, `{"version":1,"project_uid":%q,"origin":%q}`, project.UID, origin)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/lease") {
			_, _ = w.Write([]byte(`{"held":false}`))
			return
		}
		if !strings.Contains(r.URL.Path, "/federation/docbank/") {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"signature_invalid","message":"private remote detail"}}`))
	}))
	t.Cleanup(upstream.Close)
	_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: upstream.URL, HubProjectID: 1, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "operator", AllowInsecure: true})
	require.NoError(t, err)
	manager := newUISessionManager(t, "http://127.0.0.1:27123", "instance_a")
	server := testenv.NewServer(httpd.Config{DB: store, WebSessions: manager, FederationCredentials: uiCapabilityCredentials{credential: config.FederationCredential{HubURL: upstream.URL, HubProjectID: 1, Token: "fixture", AllowInsecure: true}}})
	t.Cleanup(func() { _ = server.Close() })
	handler, err := server.HandlerFor(httpd.ListenerPolicy{Kind: httpd.ListenerBrowser, Origin: "http://127.0.0.1:27123", RequireBrowserSession: true, AllowLocalSession: true})
	require.NoError(t, err)
	issued, err := manager.IssueSession(httpd.Principal{Kind: httpd.PrincipalWebLocal}, "/kata")
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:27123/api/v1/projects/%d/issues/%s/attachments/file/content", project.ID, issue.UID), nil)
	request.AddCookie(manager.Cookie(issued.Cookie))
	request.Header.Set(httpd.WebSessionHeader, issued.Session)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusBadGateway, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "hub_credential_rejected")
	endpoint := fmt.Sprintf("http://127.0.0.1:27123/api/v1/projects/%d/issues/%s/attachments", project.ID, issue.UID)
	for _, tc := range []struct{ name, path, body, contentType string }{
		{"upload", endpoint + "?name=file.pdf&actor=operator", "file bytes", "application/octet-stream"},
		{"link", endpoint + "/links", `{"path":"/kata/file.pdf","actor":"operator"}`, "application/json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, strings.NewReader(tc.body))
			request.AddCookie(manager.Cookie(issued.Cookie))
			request.Header.Set(httpd.WebSessionHeader, issued.Session)
			request.Header.Set(httpd.WebCSRFHeader, issued.CSRF)
			request.Header.Set("Origin", "http://127.0.0.1:27123")
			request.Header.Set("Content-Type", tc.contentType)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			require.Equal(t, http.StatusBadGateway, response.Code, response.Body.String())
			require.Contains(t, response.Body.String(), "hub_credential_rejected")
		})
	}
}

func TestUIAttachmentCapabilityWithoutLocalVault(t *testing.T) {
	store := testfix.OpenStore(t)
	project, err := store.CreateProject(t.Context(), "project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "issue", Author: "operator"})
	require.NoError(t, err)
	cfg := httpd.Config{DB: store, UIStore: store}
	capability := func(selected string) bool {
		t.Helper()
		server := testenv.NewServer(cfg)
		defer func() { _ = server.Close() }()
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/ui/snapshot?view=all-open&selected_issue_uid="+selected, nil)
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var snapshot struct {
			Capabilities struct {
				Attachments bool `json:"attachments"`
			} `json:"capabilities"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &snapshot))
		return snapshot.Capabilities.Attachments
	}
	require.False(t, capability(issue.UID))
	_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	require.False(t, capability(issue.UID))
	_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "operator"})
	require.NoError(t, err)
	require.True(t, capability(issue.UID))
	standalone, err := store.CreateProject(t.Context(), "standalone")
	require.NoError(t, err)
	standaloneIssue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: standalone.ID, Title: "issue", Author: "operator"})
	require.NoError(t, err)
	require.True(t, capability(standaloneIssue.UID))
	require.True(t, capability(""))
	server := testenv.NewServer(cfg)
	defer func() { _ = server.Close() }()
	url := "/api/v1/ui/snapshot?view=all-open&selected_issue_uid=" + issue.UID
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	etag := response.Header().Get("ETag")
	require.NotEmpty(t, etag)
	_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: project.UID, Enabled: false, PushEnabled: true, Actor: "operator"})
	require.NoError(t, err)
	request = httptest.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	request.Header.Set("If-None-Match", etag)
	response = httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.NotContains(t, response.Body.String(), `"attachments":true`)
	require.False(t, capability(issue.UID))
	cfg.Docbank = docbank.NewClient("https://vault.example", func() (string, error) { return "fixture", nil })
	require.True(t, capability(issue.UID))
	_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "operator"})
	require.NoError(t, err)
	require.True(t, capability(issue.UID))
	_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	require.True(t, capability(issue.UID))
}

func TestIssueLocalUISession(t *testing.T) {
	store := testfix.OpenStore(t)
	manager := newUISessionManager(t, "http://127.0.0.1:27123", "instance_a")
	server := testenv.NewServer(httpd.Config{
		DB: store, StartedAt: time.Now().UTC(), WebSessions: manager,
	})
	defer func() { _ = server.Close() }()
	handler, err := server.HandlerFor(httpd.ListenerPolicy{
		Kind: httpd.ListenerBrowser, Origin: "http://127.0.0.1:27123",
		RequireBrowserSession: true, AllowLocalSession: true,
	})
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:27123/api/v1/ui/session/local", bytes.NewBufferString(`{"return_path":"/kata?view=today"}`))
	request.Host = "127.0.0.1:27123"
	request.RemoteAddr = "127.0.0.1:40123"
	request.Header.Set("Origin", "http://127.0.0.1:27123")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	require.Equal(t, http.StatusOK, response.Code)
	assert.NotEmpty(t, response.Header().Get("Set-Cookie"))
	var session uiSessionResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &session))
	assert.NotEmpty(t, session.Session)
	assert.NotEmpty(t, session.CSRF)
	assert.Equal(t, "/kata?view=today", session.ReturnPath)
	assert.True(t, session.Writable)
	assert.False(t, session.TokenAuditRead)
}

func TestBootstrapUISessionAdvertisesCredentialAuditWithoutIssueWrites(t *testing.T) {
	manager := newUISessionManager(t, "https://daemon.example", "instance_a")
	issued, err := manager.IssueSession(httpd.Principal{Kind: httpd.PrincipalBootstrap}, "/kata?view=credentials")
	require.NoError(t, err)
	response := httptest.NewRecorder()

	issueHTTPSession(response, manager, issued)

	require.Equal(t, http.StatusOK, response.Code)
	var session uiSessionResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &session))
	assert.False(t, session.Writable)
	assert.True(t, session.TokenAuditRead)
}

func TestIssueTrustedProxyUISession(t *testing.T) {
	store := testfix.OpenStore(t)
	manager := newUISessionManager(t, "https://daemon.example", "instance_a")
	server := testenv.NewServer(httpd.Config{
		DB: store, StartedAt: time.Now().UTC(), WebSessions: manager,
		Auth: config.AuthConfig{Proxy: config.ProxyConfig{
			TrustedActorHeader:    "X-Kata-Actor",
			TrustedProxyListeners: []string{"127.0.0.1:27123"},
		}},
	})
	defer func() { _ = server.Close() }()
	handler, err := server.HandlerFor(httpd.ListenerPolicy{
		Kind: httpd.ListenerBrowser, Origin: "https://daemon.example", RequireBrowserSession: true,
	})
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://daemon.example/api/v1/ui/session/proxy",
		bytes.NewBufferString(`{"return_path":"/kata?view=today"}`))
	request = request.WithContext(context.WithValue(request.Context(), http.LocalAddrContextKey,
		&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 27123}))
	request.Host = "daemon.example"
	request.RemoteAddr = "127.0.0.1:40123"
	request.Header.Set("Origin", "https://daemon.example")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Kata-Actor", "user-a")
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var session uiSessionResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &session))
	assert.NotEmpty(t, session.Session)
	assert.NotEmpty(t, session.CSRF)
	assert.Equal(t, "identity", session.ActorPolicy)
}

func TestWebLocalSessionProjectInitPath(t *testing.T) {
	store := testfix.OpenStore(t)
	manager := newUISessionManager(t, "http://127.0.0.1:27123", "instance_a")
	server := testenv.NewServer(httpd.Config{DB: store, StartedAt: time.Now().UTC(), WebSessions: manager})
	defer func() { _ = server.Close() }()
	handler, err := server.HandlerFor(httpd.ListenerPolicy{Kind: httpd.ListenerBrowser, Origin: "http://127.0.0.1:27123", RequireBrowserSession: true, AllowLocalSession: true})
	require.NoError(t, err)
	issued, err := manager.IssueSession(httpd.Principal{Kind: httpd.PrincipalWebLocal}, "/kata")
	require.NoError(t, err)
	post := func(t *testing.T, payload map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(payload)
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:27123/api/v1/projects", bytes.NewReader(body))
		request.Host = "127.0.0.1:27123"
		request.RemoteAddr = "127.0.0.1:40123"
		request.Header.Set("Origin", "http://127.0.0.1:27123")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set(httpd.WebSessionHeader, issued.Session)
		request.Header.Set(httpd.WebCSRFHeader, issued.CSRF)
		request.AddCookie(manager.Cookie(issued.Cookie))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}

	for _, failure := range []string{"syntax", "read"} {
		t.Run("local config "+failure, func(t *testing.T) {
			checkout := testfix.InitGitRepo(t)
			path := filepath.Join(checkout, config.LocalConfigFilename)
			if failure == "syntax" {
				require.NoError(t, os.WriteFile(path, []byte("version = sentinelvalue\n"), 0o600))
				_, err := config.ReadLocalConfigNoFollow(checkout)
				require.ErrorContains(t, err, "sentinelvalue")
			} else {
				require.NoError(t, os.Mkdir(path, 0o700))
				_, err := config.ReadLocalConfigNoFollow(checkout)
				require.Error(t, err)
			}
			response := post(t, map[string]any{"start_path": checkout, "actor": "user-a"})
			require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
			var envelope api.ErrorEnvelope
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &envelope))
			assert.Equal(t, "validation", envelope.Error.Code)
			assert.Equal(t, "Cannot read or parse .kata.local.toml", envelope.Error.Message)
			assert.NotContains(t, response.Body.String(), "sentinelvalue")
			assert.NotContains(t, response.Body.String(), checkout)
		})
	}

	t.Run("symlinked gitignore", func(t *testing.T) {
		checkout := testfix.InitGitRepo(t)
		target := filepath.Join(t.TempDir(), "outside")
		original := []byte("existing content\n")
		require.NoError(t, os.WriteFile(target, original, 0o600))
		if err := os.Symlink(target, filepath.Join(checkout, ".gitignore")); err != nil && runtime.GOOS == "windows" {
			t.Skipf("symlink unavailable: %v", err)
		} else {
			require.NoError(t, err)
		}
		response := post(t, map[string]any{"start_path": checkout, "actor": "user-a"})
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		assert.Contains(t, response.Body.String(), `"warning"`)
		got, err := os.ReadFile(target) //nolint:gosec // The path is a temporary test fixture.
		require.NoError(t, err)
		assert.Equal(t, original, got)
	})

	t.Run("symlinked project config", func(t *testing.T) {
		checkout := testfix.InitGitRepo(t)
		target := filepath.Join(t.TempDir(), "outside.toml")
		link := filepath.Join(checkout, config.ProjectConfigFilename)
		if err := os.Symlink(target, link); err != nil && runtime.GOOS == "windows" {
			t.Skipf("symlink unavailable: %v", err)
		} else {
			require.NoError(t, err)
		}
		response := post(t, map[string]any{"start_path": checkout, "name": "symlink-project", "actor": "user-a"})
		assert.NoFileExists(t, target)
		assert.Equal(t, http.StatusConflict, response.Code, response.Body.String())
		_, err := store.ProjectByName(t.Context(), "symlink-project")
		assert.ErrorIs(t, err, db.ErrNotFound)
		info, err := os.Lstat(link)
		require.NoError(t, err)
		assert.NotZero(t, info.Mode()&os.ModeSymlink)
	})

	t.Run("symlinked local config", func(t *testing.T) {
		checkout := testfix.InitGitRepo(t)
		target := filepath.Join(t.TempDir(), "outside.toml")
		require.NoError(t, os.WriteFile(target, []byte("version = \"private content\"\n"), 0o600))
		if err := os.Symlink(target, filepath.Join(checkout, config.LocalConfigFilename)); err != nil && runtime.GOOS == "windows" {
			t.Skipf("symlink unavailable: %v", err)
		} else {
			require.NoError(t, err)
		}
		response := post(t, map[string]any{"start_path": checkout, "name": "local-link-project", "actor": "user-a"})
		assert.Equal(t, http.StatusConflict, response.Code, response.Body.String())
		assert.NotContains(t, response.Body.String(), "private content")
		assert.NoFileExists(t, filepath.Join(checkout, config.ProjectConfigFilename))
		_, err := store.ProjectByName(t.Context(), "local-link-project")
		assert.ErrorIs(t, err, db.ErrNotFound)
	})

	t.Run("local server override", func(t *testing.T) {
		for _, tc := range []struct {
			name, server string
		}{
			{"url", `url = "https://example.com"`},
			{"daemon", `daemon = "remote"`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				checkout := testfix.InitGitRepo(t)
				local := filepath.Join(checkout, config.LocalConfigFilename)
				original := []byte("version = 1\n[server]\n" + tc.server + "\n")
				require.NoError(t, os.WriteFile(local, original, 0o600))
				response := post(t, map[string]any{"start_path": checkout, "actor": "user-a"})
				require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
				assert.Contains(t, response.Body.String(), "local_config")
				got, err := os.ReadFile(local) //nolint:gosec // The path is a temporary test fixture.
				require.NoError(t, err)
				assert.Equal(t, original, got)
				assert.NoFileExists(t, filepath.Join(checkout, ".kata.toml"))
				assert.NoFileExists(t, filepath.Join(checkout, ".gitignore"))
			})
		}
	})

	t.Run("local server override in new workspace", func(t *testing.T) {
		workspace := t.TempDir()
		local := filepath.Join(workspace, config.LocalConfigFilename)
		original := []byte("version = 1\n[server]\nurl = \"https://example.com\"\n")
		require.NoError(t, os.WriteFile(local, original, 0o600))
		response := post(t, map[string]any{"start_path": workspace, "name": "new-workspace", "actor": "user-a"})
		require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
		assert.Contains(t, response.Body.String(), "local_config_server_conflict")
		assert.NoFileExists(t, filepath.Join(workspace, config.ProjectConfigFilename))
		got, err := os.ReadFile(local) //nolint:gosec // The path is a temporary test fixture.
		require.NoError(t, err)
		assert.Equal(t, original, got)
		_, err = store.ProjectByName(t.Context(), "new-workspace")
		assert.ErrorIs(t, err, db.ErrNotFound)
	})

	t.Run("root server override beneath nested local config", func(t *testing.T) {
		checkout := testfix.InitGitRepo(t)
		nested := filepath.Join(checkout, "nested")
		require.NoError(t, os.Mkdir(nested, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(checkout, config.LocalConfigFilename), []byte("version = 1\n[server]\nurl = \"https://example.com\"\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(nested, config.LocalConfigFilename), []byte("version = 1\n"), 0o600))
		response := post(t, map[string]any{"start_path": nested, "name": "nested-project", "actor": "user-a"})
		require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
		assert.Contains(t, response.Body.String(), "local_config_server_conflict")
		assert.NoFileExists(t, filepath.Join(checkout, config.ProjectConfigFilename))
		_, err := store.ProjectByName(t.Context(), "nested-project")
		assert.ErrorIs(t, err, db.ErrNotFound)
	})

	t.Run("tracked root server override beneath nested local config", func(t *testing.T) {
		checkout := testfix.InitGitRepo(t)
		nested := filepath.Join(checkout, "nested")
		require.NoError(t, os.Mkdir(nested, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(checkout, config.LocalConfigFilename), []byte("version = 1\n[server]\nurl = \"https://example.com\"\n"), 0o600))
		testfix.RunGit(t, checkout, "add", "-f", config.LocalConfigFilename)
		require.NoError(t, os.WriteFile(filepath.Join(nested, config.LocalConfigFilename), []byte("version = 1\n"), 0o600))
		response := post(t, map[string]any{"start_path": nested, "name": "tracked-project", "actor": "user-a"})
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		cfg, err := config.ReadProjectConfig(checkout)
		require.NoError(t, err)
		assert.Equal(t, "tracked-project", cfg.Project.Name)
	})

	t.Run("server config through symlinked subdirectory", func(t *testing.T) {
		checkout := testfix.InitGitRepo(t)
		subdir := filepath.Join(checkout, "sub")
		require.NoError(t, os.Mkdir(subdir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(checkout, config.LocalConfigFilename), []byte("version = 1\n[server]\nurl = \"https://example.com\"\n"), 0o600))
		link := filepath.Join(t.TempDir(), "checkout-subdir")
		if err := os.Symlink(subdir, link); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		response := post(t, map[string]any{"start_path": link, "actor": "user-a"})
		require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
		assert.Contains(t, response.Body.String(), "local_config_server_conflict")
		assert.NoFileExists(t, filepath.Join(checkout, config.ProjectConfigFilename))
	})

	t.Run("active remote daemon", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("KATA_HOME", home)
		require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("active_daemon = \"remote\"\n[[daemon]]\nname = \"remote\"\nurl = \"https://example.com\"\n"), 0o600))
		checkout := testfix.InitGitRepo(t)
		response := post(t, map[string]any{"start_path": checkout, "actor": "user-a"})
		require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
		assert.Contains(t, response.Body.String(), "local_config_server_conflict")
		assert.NoFileExists(t, filepath.Join(checkout, ".kata.toml"))
	})

	t.Run("malformed active daemon config", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("KATA_HOME", home)
		require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("token = secretvalue\n"), 0o600))
		checkout := testfix.InitGitRepo(t)
		response := post(t, map[string]any{"start_path": checkout, "name": "test-project", "actor": "user-a"})
		require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
		assert.Contains(t, response.Body.String(), "Cannot read or parse config.toml")
		assert.NotContains(t, response.Body.String(), "secretvalue")
		assert.NoFileExists(t, filepath.Join(checkout, config.ProjectConfigFilename))
	})

	t.Run("same remote preserves existing binding", func(t *testing.T) {
		first := testfix.InitGitRepo(t)
		second := testfix.InitGitRepo(t)
		for _, checkout := range []string{first, second} {
			testfix.RunGit(t, checkout, "remote", "add", "origin", "https://example.com/team/repo.git")
		}
		response := post(t, map[string]any{"start_path": first, "name": "alpha", "actor": "user-a"})
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		binding := filepath.Join(second, ".kata.toml")
		original := []byte("version = 1\n\n[project]\nname = \"beta\"\n")
		require.NoError(t, os.WriteFile(binding, original, 0o600))
		response = post(t, map[string]any{"start_path": second, "actor": "user-a"})
		require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
		assert.Contains(t, response.Body.String(), "project_alias_conflict")
		got, err := os.ReadFile(binding) //nolint:gosec // The path is a temporary test fixture.
		require.NoError(t, err)
		assert.Equal(t, original, got)
	})

	t.Run("relink to other project", func(t *testing.T) {
		checkout := testfix.InitGitRepo(t)
		require.NoError(t, os.WriteFile(filepath.Join(checkout, config.ProjectConfigFilename), []byte("version = 1\n[project]\nname = \"old\"\n"), 0o600))
		response := post(t, map[string]any{"start_path": checkout, "name": "new", "actor": "user-a"})
		require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
		assert.Contains(t, response.Body.String(), "project_binding_conflict")
		assert.NotContains(t, response.Body.String(), "replace=true")
	})

	t.Run("ignore write failure and retry", func(t *testing.T) {
		checkout := testfix.InitGitRepo(t)
		ignore := filepath.Join(checkout, ".gitignore")
		require.NoError(t, os.Mkdir(ignore, 0o700))
		payload := map[string]any{"start_path": checkout, "actor": "user-a"}
		response := post(t, payload)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var failure struct {
			Warning string `json:"warning"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &failure))
		assert.Equal(t, "Add .kata.local.toml to .gitignore manually.", failure.Warning)
		assert.FileExists(t, filepath.Join(checkout, ".kata.toml"))
		require.NoError(t, os.Remove(ignore))
		response = post(t, payload)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var result struct {
			Created bool `json:"created"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
		assert.False(t, result.Created)
		contents, err := os.ReadFile(ignore) //nolint:gosec // The path is a temporary test fixture.
		require.NoError(t, err)
		assert.Contains(t, string(contents), ".kata.local.toml")
	})

	t.Run("invalid request", func(t *testing.T) {
		checkout := testfix.InitGitRepo(t)
		t.Chdir(checkout)
		for _, tc := range []struct {
			name    string
			payload map[string]any
			want    int
			message string
		}{
			{"relative path", map[string]any{"start_path": ".", "actor": "user-a"}, http.StatusBadRequest, "start_path must be absolute"},
			{"alias", map[string]any{"start_path": checkout, "alias": map[string]string{"kind": "local", "identity": "local:///example"}}, http.StatusForbidden, ""},
			{"replace", map[string]any{"start_path": checkout, "replace": true}, http.StatusForbidden, ""},
			{"reassign", map[string]any{"start_path": checkout, "reassign": true}, http.StatusForbidden, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				response := post(t, tc.payload)
				assert.Equal(t, tc.want, response.Code, response.Body.String())
				if tc.message != "" {
					assert.Contains(t, response.Body.String(), tc.message)
				}
			})
		}
	})
}

type uiCapabilityCredentials struct {
	config.FederationCredentialStore
	credential config.FederationCredential
}

func (c uiCapabilityCredentials) FederationCredential(context.Context, string) (config.FederationCredential, bool, error) {
	return c.credential, true, nil
}

func TestUIAttachmentCapabilityBindingChangeInvalidatesSnapshot(t *testing.T) {
	store := testfix.OpenStore(t)
	project, err := store.CreateProject(t.Context(), "project")
	require.NoError(t, err)
	server := testenv.NewServer(httpd.Config{DB: store, UIStore: store})
	defer func() { _ = server.Close() }()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/ui/snapshot?view=all-open", nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	etag := response.Header().Get("ETag")
	require.NotEmpty(t, etag)
	_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	request = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/ui/snapshot?view=all-open", nil)
	request.Header.Set("If-None-Match", etag)
	response = httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"attachments":true`)
}
