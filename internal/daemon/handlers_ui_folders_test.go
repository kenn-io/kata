package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWebLocalFolders(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"z", "a", ".hidden"} {
		require.NoError(t, os.Mkdir(filepath.Join(root, name), 0o700))
	}
	if err := os.Symlink(filepath.Join(root, "a"), filepath.Join(root, "linked")); err != nil && runtime.GOOS == "windows" {
		t.Skipf("creating symlinks requires Windows permissions: %v", err)
	} else {
		require.NoError(t, err)
	}
	require.NoError(t, os.Symlink(filepath.Join(root, "missing"), filepath.Join(root, "broken")))
	require.NoError(t, os.WriteFile(filepath.Join(root, "file"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "a", ".git"), nil, 0o600))
	manager := newDeterministicSessionManager(t, "http://127.0.0.1:27123", "instance_a")
	server := NewServer(ServerConfig{DB: openAuthTestDB(t), StartedAt: time.Now().UTC(), WebSessions: manager})
	defer func() { _ = server.Close() }()
	handler, err := server.HandlerFor(ListenerPolicy{Kind: ListenerBrowser, Origin: "http://127.0.0.1:27123", RequireBrowserSession: true, AllowLocalSession: true})
	require.NoError(t, err)
	issued, err := manager.IssueSession(Principal{Kind: PrincipalWebLocal}, "/kata")
	require.NoError(t, err)
	request := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1:27123/api/v1/ui/folders?path="+url.QueryEscape(path), nil)
		req.Host = "127.0.0.1:27123"
		req.RemoteAddr = "127.0.0.1:40123"
		req.Header.Set(webSessionHeader, issued.Session)
		req.AddCookie(manager.Cookie(issued.Cookie))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	rec := request(root)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body struct {
		Path    string `json:"path"`
		Folders []struct {
			Name string `json:"name"`
		} `json:"folders"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, root, body.Path)
	require.Len(t, body.Folders, 4)
	require.Equal(t, ".hidden", body.Folders[0].Name)
	require.Equal(t, "a", body.Folders[1].Name)
	require.Equal(t, "linked", body.Folders[2].Name)
	require.Equal(t, "z", body.Folders[3].Name)
	require.Equal(t, http.StatusOK, request(filepath.Join(root, "linked")).Code)
	rec = request(filepath.Join(root, "a"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var checkout struct {
		Parent string `json:"parent"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &checkout))
	require.Equal(t, root, checkout.Parent)
	rec = httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/ui/folders?path="+url.QueryEscape(root), nil))
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Equal(t, http.StatusBadRequest, request("relative").Code)
	require.Equal(t, http.StatusBadRequest, request(filepath.Join(root, "missing")).Code)
}
