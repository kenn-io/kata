package daemon_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kit/safefileio"
)

func TestRemoteFileEvidence(t *testing.T) {
	original := []byte{0, 0xff, '\r', '\n'}
	digest := fmt.Sprintf("%x", sha256.Sum256(original))
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700)) //nolint:gosec // G302: private fixture for the resolver credential
	tokenFile := filepath.Join(dir, "token")
	f, err := safefileio.CreatePrivateFile(tokenFile)
	require.NoError(t, err)
	_, err = f.WriteString("resolver-fixture")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	var calls atomic.Int32
	var reply atomic.Int32
	resolver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "Bearer resolver-fixture", r.Header.Get("Authorization"))
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "/read", r.URL.RequestURI())
		var req map[string]any
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		want := map[string]any{"version": float64(1), "source": "reports", "path": "a?#.bin"}
		if req["sha256"] != nil {
			want["sha256"] = digest
		}
		assert.Equal(t, want, req)
		w.Header().Set("Kata-File-Evidence", "1")
		switch n := reply.Load(); n {
		case 0:
			_, _ = w.Write(original)
		case 1:
			if req["sha256"] == digest {
				_, _ = w.Write(original)
			} else {
				_, _ = w.Write([]byte("edit"))
			}
		case 2:
			_, _ = w.Write([]byte("edit"))
		case 3:
			w.Header().Del("Kata-File-Evidence")
			_, _ = w.Write([]byte("unrelated"))
		case 4:
			w.Header().Set("Content-Length", "10")
			_, _ = w.Write([]byte("short"))
		case 5:
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(original)
		case 307:
			http.Redirect(w, r, "/redirect", http.StatusTemporaryRedirect)
		default:
			w.WriteHeader(int(n))
		}
	}))
	t.Cleanup(resolver.Close)
	var project db.Project
	var other db.Project
	sources := map[string]config.FileEvidenceSource{}
	env := testenv.New(t, func(cfg *daemon.ServerConfig) {
		var err error
		project, err = cfg.DB.CreateProject(t.Context(), "spoke-project")
		require.NoError(t, err)
		other, err = cfg.DB.CreateProject(t.Context(), "other-project")
		require.NoError(t, err)
		sources["reports"] = config.FileEvidenceSource{ResolverURL: resolver.URL + "/read", TokenFile: tokenFile, ProjectUIDs: []string{project.UID}}
		cfg.FileEvidence.Sources = sources
	})
	create := func(p db.Project) string {
		issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: p.ID, Title: "report", Author: "alice"})
		require.NoError(t, err)
		return fmt.Sprintf("/api/v1/projects/%d/issues/%s", p.ID, issue.ShortID)
	}
	closeReport := func(url string, capture bool) int {
		resp, _ := envDoRaw(t, env, "POST", url+"/actions/close", map[string]any{
			"actor": "alice", "reason": "done", "message": "Verified the final byte sequence against the original report.",
			"evidence": []any{map[string]any{"type": "file", "file": map[string]any{"source": "reports", "path": "a?#.bin", "capture_sha256": capture}}},
		}, nil)
		return resp.StatusCode
	}
	require.Equal(t, 400, closeReport(create(other), true))
	require.Zero(t, calls.Load())
	url := create(project)
	for _, code := range []int32{3, 4, 5, 307, 409} {
		reply.Store(code)
		before := calls.Load()
		require.Equal(t, 400, closeReport(url, true))
		require.Equal(t, before+1, calls.Load())
	}
	reply.Store(0)
	require.Equal(t, 200, closeReport(url, true))
	read := func(base, query string) daemon.FileEvidenceBody {
		resp, raw := envDoRaw(t, env, "GET", base+"/file-evidence?content=true"+query, nil, nil)
		require.Equal(t, 200, resp.StatusCode, string(raw))
		var got daemon.FileEvidenceBody
		require.NoError(t, json.Unmarshal(raw, &got))
		return got
	}
	got := read(url, "")
	require.Equal(t, "unchanged", got.Status)
	require.Equal(t, digest, got.Reference.SHA256)
	require.Equal(t, int64(len(original)), *got.Reference.Size)
	require.Equal(t, original, got.Content)
	require.Equal(t, fmt.Sprintf("v1:%x", sha256.Sum256([]byte(resolver.URL+"/read\x00"+project.UID))), got.Reference.ResolverID)

	// Anonymous --insecure-readonly callers must not trigger remote resolver reads with the operator's token.
	roServer := daemon.NewServer(daemon.ServerConfig{
		DB:               env.DB,
		InsecureReadonly: true,
		FileEvidence:     config.FileEvidenceConfig{Sources: sources},
	})
	t.Cleanup(func() { require.NoError(t, roServer.Close()) })
	roReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, url+"/file-evidence?content=true", nil)
	roReq.RemoteAddr = "192.168.1.10:43210"
	roReq = roReq.WithContext(context.WithValue(roReq.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("192.168.1.20"), Port: 7777}))
	roBefore := calls.Load()
	roRec := httptest.NewRecorder()
	roServer.Handler().ServeHTTP(roRec, roReq)
	require.Equal(t, http.StatusForbidden, roRec.Code, roRec.Body.String())
	require.Contains(t, roRec.Body.String(), "file_evidence_forbidden")
	require.Equal(t, roBefore, calls.Load())
	reply.Store(1)
	require.Equal(t, "changed", read(url, "").Status)
	got = read(url, "&historical=true")
	require.Equal(t, "history-verified", got.Status)
	require.Equal(t, original, got.Content)
	for code, want := range map[int32]string{2: "history-unavailable", 404: "missing", 410: "history-unavailable", 409: "changed-during-read", 500: "unreachable"} {
		reply.Store(code)
		got = read(url, "&historical=true")
		assert.Equal(t, want, got.Status)
		assert.Nil(t, got.Content)
	}
	reply.Store(0)
	unverified := create(project)
	require.Equal(t, 200, closeReport(unverified, false))
	require.Equal(t, "unverified", read(unverified, "").Status)
	before := calls.Load()
	require.Equal(t, "history-unavailable", read(unverified, "&historical=true").Status)
	require.Equal(t, before, calls.Load())

	// Merge rewrites the event project. Removing the source grant must still
	// reject the read without exposing the path to the resolver.
	sources["reports"] = config.FileEvidenceSource{ResolverURL: resolver.URL + "/read", TokenFile: tokenFile, ProjectUIDs: []string{project.UID, other.UID}}
	_, err = env.DB.MergeProjects(t.Context(), db.MergeProjectsParams{SourceProjectID: project.ID, TargetProjectID: other.ID, Actor: "alice"})
	require.NoError(t, err)
	mergedURL := strings.Replace(url, fmt.Sprintf("/projects/%d/", project.ID), fmt.Sprintf("/projects/%d/", other.ID), 1)
	require.Equal(t, "unchanged", read(mergedURL, "").Status)
	sources["reports"] = config.FileEvidenceSource{ResolverURL: resolver.URL + "/read", TokenFile: tokenFile, ProjectUIDs: []string{other.UID}}
	before = calls.Load()
	got = read(mergedURL, "")
	require.Equal(t, "unreachable", got.Status)
	require.Nil(t, got.Content)
	require.Equal(t, before, calls.Load())
}
