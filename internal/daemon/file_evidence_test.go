package daemon

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

func TestFileEvidence_SecurityConfinementSizeCapAndForeignOrigin(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.txt")
	require.NoError(t, os.WriteFile(outside, []byte("secret"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "small.txt"), []byte("1234567890"), 0o600))

	cfg := config.FileEvidenceConfig{
		Sources: map[string]config.FileEvidenceSource{
			"docs": {Root: root, SHA256: true},
		},
	}

	// Symlink escape is rejected at capture time.
	if runtime.GOOS != "windows" {
		linkPath := filepath.Join(root, "escape.txt")
		require.NoError(t, os.Symlink(outside, linkPath))
		_, err := captureFileReference(t.Context(), cfg, db.FileEvidenceRef{Source: "docs", Path: "escape.txt"}, "inst-1", "project", db.MaxFileEvidenceBytes)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid-file")
	}

	// Size cap rejects files exceeding maxBytes using a small fixture.
	_, err := captureFileReference(t.Context(), cfg, db.FileEvidenceRef{Source: "docs", Path: "small.txt"}, "inst-1", "project", 8)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "too-large")

	// Foreign origin never touches local disk even when the alias and file exist.
	foreignRef := db.FreezeFileEvidence(db.FileEvidenceRef{Source: "docs", Path: "small.txt"}, "other-daemon", []byte("1234567890"), true)
	status, content := verifyFileReference(t.Context(), cfg, foreignRef, "local-daemon", "project", "project", false, db.MaxFileEvidenceBytes)
	assert.Equal(t, "foreign-origin", status)
	assert.Nil(t, content)

	// Unconfigured source is refused at capture time.
	_, err = captureFileReference(t.Context(), cfg, db.FileEvidenceRef{Source: "missing", Path: "small.txt"}, "inst-1", "project", db.MaxFileEvidenceBytes)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not configured")
}

func TestFileEvidenceRemoteAuthority(t *testing.T) {
	const original = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	const moved = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Kata-File-Evidence", "1")
		_, _ = w.Write([]byte("file"))
	}))
	t.Cleanup(srv.Close)
	source := config.FileEvidenceSource{ResolverURL: srv.URL, ProjectUIDs: []string{original, moved}}
	cfg := config.FileEvidenceConfig{Sources: map[string]config.FileEvidenceSource{"reports": source}}
	ref := db.FreezeFileEvidence(db.FileEvidenceRef{Source: "reports", Path: "a"}, "origin", []byte("file"), true)
	ref.ResolverID = resolverID(srv.URL)
	verify := func(origin, want string) {
		t.Helper()
		status, raw := verifyFileReference(t.Context(), cfg, ref, origin, moved, original, false, 4)
		require.Equal(t, want, status)
		if want != "unchanged" {
			require.Nil(t, raw)
		}
	}
	verify("origin", "unchanged")
	verify("replica", "foreign-origin")
	for _, grant := range []string{original, moved} {
		cfg.Sources["reports"] = config.FileEvidenceSource{ResolverURL: srv.URL, ProjectUIDs: []string{grant}}
		verify("origin", "unreachable")
	}
	cfg.Sources["reports"] = config.FileEvidenceSource{Root: t.TempDir()}
	verify("origin", "unreachable")
	cfg.Sources["reports"] = source
	ref.ResolverID = resolverID(srv.URL + "/different")
	verify("origin", "unreachable")
	ref.ResolverID = ""
	verify("origin", "unreachable")
	require.EqualValues(t, 1, calls.Load())
}
