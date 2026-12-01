package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/testfix"
)

func TestBrowserAttachmentRequestsMapRemoteAuthenticationFailure(t *testing.T) {
	store := openAuthTestDB(t)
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
	manager := newDeterministicSessionManager(t, "http://127.0.0.1:27123", "instance_a")
	server := NewServer(ServerConfig{DB: store, WebSessions: manager, FederationCredentials: uiCapabilityCredentials{credential: config.FederationCredential{HubURL: upstream.URL, HubProjectID: 1, Token: "fixture", AllowInsecure: true}}})
	t.Cleanup(func() { _ = server.Close() })
	handler, err := server.HandlerFor(ListenerPolicy{Kind: ListenerBrowser, Origin: "http://127.0.0.1:27123", RequireBrowserSession: true, AllowLocalSession: true})
	require.NoError(t, err)
	issued, err := manager.IssueSession(Principal{Kind: PrincipalWebLocal}, "/kata")
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:27123/api/v1/projects/%d/issues/%s/attachments/file/content", project.ID, issue.UID), nil)
	request.AddCookie(manager.Cookie(issued.Cookie))
	request.Header.Set(webSessionHeader, issued.Session)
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
			request.Header.Set(webSessionHeader, issued.Session)
			request.Header.Set(webCSRFHeader, issued.CSRF)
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
	store := openAuthTestDB(t)
	project, err := store.CreateProject(t.Context(), "project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "issue", Author: "operator"})
	require.NoError(t, err)
	cfg := ServerConfig{DB: store, UIStore: store}
	capability := func(selected string) bool {
		t.Helper()
		server := NewServer(cfg)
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
	server := NewServer(cfg)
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
	store := openAuthTestDB(t)
	manager := newDeterministicSessionManager(t, "http://127.0.0.1:27123", "instance_a")
	server := NewServer(ServerConfig{
		DB: store, StartedAt: time.Now().UTC(), WebSessions: manager,
	})
	defer func() { _ = server.Close() }()
	handler, err := server.HandlerFor(ListenerPolicy{
		Kind: ListenerBrowser, Origin: "http://127.0.0.1:27123",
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
	manager := newDeterministicSessionManager(t, "https://daemon.example", "instance_a")
	issued, err := manager.IssueSession(Principal{Kind: PrincipalBootstrap}, "/kata?view=credentials")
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
	store := openAuthTestDB(t)
	manager := newDeterministicSessionManager(t, "https://daemon.example", "instance_a")
	server := NewServer(ServerConfig{
		DB: store, StartedAt: time.Now().UTC(), WebSessions: manager,
		Auth: config.AuthConfig{Proxy: config.ProxyConfig{
			TrustedActorHeader:    "X-Kata-Actor",
			TrustedProxyListeners: []string{"127.0.0.1:27123"},
		}},
	})
	defer func() { _ = server.Close() }()
	handler, err := server.HandlerFor(ListenerPolicy{
		Kind: ListenerBrowser, Origin: "https://daemon.example", RequireBrowserSession: true,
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
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		if strings.HasPrefix(key, "GIT_") {
			t.Setenv(key, "")
			require.NoError(t, os.Unsetenv(key))
		}
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	store := openAuthTestDB(t)
	manager := newDeterministicSessionManager(t, "http://127.0.0.1:27123", "instance_a")
	server := NewServer(ServerConfig{
		DB: store, StartedAt: time.Now().UTC(), WebSessions: manager,
	})
	defer func() { _ = server.Close() }()
	handler, err := server.HandlerFor(ListenerPolicy{
		Kind: ListenerBrowser, Origin: "http://127.0.0.1:27123",
		RequireBrowserSession: true, AllowLocalSession: true,
	})
	require.NoError(t, err)
	issued, err := manager.IssueSession(Principal{Kind: PrincipalWebLocal}, "/kata")
	require.NoError(t, err)
	checkout := testfix.InitGitRepo(t)
	existingCheckout := testfix.InitGitRepo(t)
	plainDirectory := t.TempDir()
	failedCheckout := testfix.InitGitRepo(t)
	configCheckout := testfix.InitGitRepo(t)
	require.NoError(t, os.Mkdir(filepath.Join(failedCheckout, ".gitignore"), 0o700))
	_, err = store.CreateProject(t.Context(), "existing-project")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(checkout, ".gitignore"), []byte("*.log\n"), 0o600))
	for _, tc := range []struct {
		name      string
		startPath string
		want      int
		extra     map[string]any
	}{
		{name: "filesystem path", startPath: checkout, want: http.StatusOK},
		{name: "retry", startPath: checkout, want: http.StatusOK},
		{name: "existing project", startPath: existingCheckout, extra: map[string]any{"name": "existing-project"}, want: http.StatusOK},
		{name: "non-git folder", startPath: plainDirectory, extra: map[string]any{"name": "existing-project"}, want: http.StatusOK},
		{name: "ignore write failure", startPath: failedCheckout, want: http.StatusConflict},
		{name: "ignore write retry", startPath: failedCheckout, want: http.StatusOK},
		{name: "config write failure", startPath: configCheckout, want: http.StatusInternalServerError},
		{name: "config write retry", startPath: configCheckout, want: http.StatusOK},
		{name: "whitespace-only path", startPath: " ", want: http.StatusBadRequest},
		{name: "relative path", startPath: "relative", want: http.StatusBadRequest},
		{name: "alias", startPath: checkout, extra: map[string]any{"alias": map[string]string{"kind": "local", "identity": "local:///example"}}, want: http.StatusForbidden},
		{name: "replace", startPath: checkout, extra: map[string]any{"replace": true}, want: http.StatusForbidden},
		{name: "reassign", startPath: checkout, extra: map[string]any{"reassign": true}, want: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if strings.HasPrefix(tc.name, "config write") && runtime.GOOS == "windows" {
				t.Skip("directory permissions differ on Windows")
			}
			if tc.name == "config write failure" {
				require.NoError(t, os.Chmod(configCheckout, 0o500))       //nolint:gosec // This fixture must be searchable but unwritable.
				t.Cleanup(func() { _ = os.Chmod(configCheckout, 0o700) }) //nolint:gosec // Restore access to the fixture directory.
			}
			payload := map[string]any{"start_path": tc.startPath, "actor": "user-a"}
			maps.Copy(payload, tc.extra)
			body, err := json.Marshal(payload)
			require.NoError(t, err)
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:27123/api/v1/projects", bytes.NewReader(body))
			request.Host = "127.0.0.1:27123"
			request.RemoteAddr = "127.0.0.1:40123"
			request.Header.Set("Origin", "http://127.0.0.1:27123")
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set(webSessionHeader, issued.Session)
			request.Header.Set(webCSRFHeader, issued.CSRF)
			request.AddCookie(manager.Cookie(issued.Cookie))
			response := httptest.NewRecorder()

			handler.ServeHTTP(response, request)

			assert.Equal(t, tc.want, response.Code, response.Body.String())
			if tc.name == "config write failure" {
				require.NoError(t, os.Chmod(configCheckout, 0o700)) //nolint:gosec // Restore access to the fixture directory.
			}
			if tc.name == "ignore write failure" {
				assert.Contains(t, response.Body.String(), `"code":"gitignore_update_failed"`)
				assert.Contains(t, response.Body.String(), "Fix .gitignore, then retry.")
				var failure struct {
					Error struct {
						Message string `json:"message"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &failure))
				assert.Contains(t, failure.Error.Message, filepath.Join(failedCheckout, ".gitignore"))
				_, err := os.Stat(filepath.Join(failedCheckout, ".kata.toml"))
				require.NoError(t, err)
				require.NoError(t, os.Remove(filepath.Join(failedCheckout, ".gitignore")))
			}
			if tc.name == "ignore write retry" {
				contents, err := os.ReadFile(filepath.Join(failedCheckout, ".gitignore")) //nolint:gosec // The path is a temporary test fixture.
				require.NoError(t, err)
				assert.Equal(t, ".kata.local.toml\n", string(contents))
			}
			if tc.name == "non-git folder" {
				assert.Contains(t, response.Body.String(), `"alias_kind":"local"`)
			}
			if tc.name == "existing project" && response.Code == http.StatusOK {
				var body struct {
					Created bool `json:"created"`
					Project struct {
						Name string `json:"name"`
					} `json:"project"`
				}
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
				assert.False(t, body.Created)
				assert.Equal(t, "existing-project", body.Project.Name)
			}
		})
	}
	data, err := os.ReadFile(filepath.Join(checkout, ".gitignore")) //nolint:gosec // The path is a temporary test fixture.
	require.NoError(t, err)
	assert.Equal(t, "*.log\n.kata.local.toml\n", string(data))
	cmd := exec.CommandContext(t.Context(), "git", "-C", checkout, "check-ignore", "--no-index", "-q", ".kata.local.toml") //nolint:gosec // The directory is a temporary test fixture.
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	_, err = os.Stat(filepath.Join(checkout, ".kata.toml"))
	require.NoError(t, err)
	body, err := json.Marshal(map[string]string{"start_path": checkout})
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/projects/resolve", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"project"`)
}

type uiCapabilityCredentials struct {
	config.FederationCredentialStore
	credential config.FederationCredential
}

func (c uiCapabilityCredentials) FederationCredential(context.Context, string) (config.FederationCredential, bool, error) {
	return c.credential, true, nil
}

func TestUIAttachmentCapabilityBindingChangeInvalidatesSnapshot(t *testing.T) {
	store := openAuthTestDB(t)
	project, err := store.CreateProject(t.Context(), "project")
	require.NoError(t, err)
	server := NewServer(ServerConfig{DB: store, UIStore: store})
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
