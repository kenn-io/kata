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

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func TestWebLocalFolders(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"z", "a", ".hidden"} {
		require.NoError(t, os.Mkdir(filepath.Join(root, name), 0o700))
	}
	for _, link := range []struct{ target, name string }{{"a", "linked"}, {"missing", "broken"}} {
		if err := os.Symlink(filepath.Join(root, link.target), filepath.Join(root, link.name)); err != nil && runtime.GOOS == "windows" {
			t.Skipf("creating symlinks requires Windows permissions: %v", err)
		} else {
			require.NoError(t, err)
		}
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "file"), nil, 0o600))
	manager := daemontest.NewUISessionManager(t, "http://127.0.0.1:27123", "instance_a")
	server := testenv.NewServer(httpd.Config{DB: testfix.OpenStore(t), StartedAt: time.Now().UTC(), WebSessions: manager})
	defer func() { _ = server.Close() }()
	handler, err := server.HandlerFor(httpd.ListenerPolicy{Kind: httpd.ListenerBrowser, Origin: "http://127.0.0.1:27123", RequireBrowserSession: true, AllowLocalSession: true})
	require.NoError(t, err)
	issued, err := manager.IssueSession(httpd.Principal{Kind: httpd.PrincipalWebLocal}, "/kata")
	require.NoError(t, err)
	request := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1:27123/api/v1/ui/folders?path="+url.QueryEscape(path), nil)
		req.Host = "127.0.0.1:27123"
		req.RemoteAddr = "127.0.0.1:40123"
		req.Header.Set(httpd.WebSessionHeader, issued.Session)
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
	var folder struct {
		Parent string `json:"parent"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &folder))
	require.Equal(t, root, folder.Parent)
	rec = httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/ui/folders?path="+url.QueryEscape(root), nil))
	require.Equal(t, http.StatusForbidden, rec.Code)
	t.Chdir(root)
	rec = request(".")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "path must be absolute")
	require.Equal(t, http.StatusBadRequest, request(filepath.Join(root, "missing")).Code)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", root)
	} else {
		t.Setenv("HOME", root)
	}
	rec = request("~/a")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, filepath.Join(root, "a"), body.Path)
}
