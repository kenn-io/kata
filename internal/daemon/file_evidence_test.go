package daemon

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

type expiredAfterFirstCheck struct {
	context.Context
	checks int
}

type deadlineObservedContext struct {
	context.Context
	observed bool
}

func (c *deadlineObservedContext) Deadline() (time.Time, bool) {
	c.observed = true
	return c.Context.Deadline()
}

func TestFileEvidenceVerificationSetsLocalReadDeadline(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "report"), []byte("content"), 0o600))
	cfg := config.FileEvidenceConfig{Sources: map[string]config.FileEvidenceSource{"docs": {Root: root}}}
	ref := db.FreezeFileEvidence(db.FileEvidenceRef{Source: "docs", Path: "report"}, "origin", []byte("content"), true)
	ctx := &deadlineObservedContext{Context: t.Context()}
	status, raw := verifyFileReference(ctx, cfg, ref, "origin", "project", false, db.MaxFileEvidenceBytes)
	require.Equal(t, "unchanged", status)
	require.Equal(t, []byte("content"), raw)
	require.True(t, ctx.observed, "verification must derive a deadline even for local reads")
}

func (c *expiredAfterFirstCheck) Err() error {
	c.checks++
	if c.checks > 1 {
		return context.DeadlineExceeded
	}
	return nil
}

func TestFileEvidenceCaptureRejectsExpiredLocalRead(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "report"), []byte("content"), 0o600))
	cfg := config.FileEvidenceConfig{Sources: map[string]config.FileEvidenceSource{"docs": {Root: root}}}
	ctx := &expiredAfterFirstCheck{Context: t.Context()}
	_, err := captureFileReference(ctx, cfg, db.FileEvidenceRef{Source: "docs", Path: "report"}, "origin", "project", db.MaxFileEvidenceBytes)
	require.ErrorContains(t, err, "unreachable")
}

type fileEvidenceTestStorage struct{ db.Storage }

func (fileEvidenceTestStorage) InstanceUID() string { return "origin" }

func TestFileEvidenceCaptureRejectsInvalidEmbeddedConfig(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "report"), []byte("content"), 0o600))
	cfg := ServerConfig{DB: fileEvidenceTestStorage{}, FileEvidence: config.FileEvidenceConfig{Sources: map[string]config.FileEvidenceSource{
		"docs": {Root: root}, "bad": {Root: "relative"},
	}}}
	evidence := []db.Evidence{{Type: "file", File: &db.FileEvidenceRef{Source: "docs", Path: "report"}}}
	require.ErrorContains(t, captureFileEvidence(t.Context(), cfg, "project", evidence), "absolute root")
}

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
	status, content := verifyFileReference(t.Context(), cfg, foreignRef, "local-daemon", "project", false, db.MaxFileEvidenceBytes)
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Kata-File-Evidence", "1")
		_, _ = w.Write([]byte("file"))
	}))
	t.Cleanup(srv.Close)
	source := config.FileEvidenceSource{ResolverURL: srv.URL, ProjectUIDs: []string{original, moved}}
	cfg := config.FileEvidenceConfig{Sources: map[string]config.FileEvidenceSource{"reports": source}}
	ref := db.FreezeFileEvidence(db.FileEvidenceRef{Source: "reports", Path: "a"}, "origin", []byte("file"), true)
	ref.ResolverID = fmt.Sprintf("v1:%x", sha256.Sum256([]byte(srv.URL+"\x00"+original)))
	verify := func(origin, want string) {
		t.Helper()
		status, raw := verifyFileReference(t.Context(), cfg, ref, origin, moved, false, 4)
		require.Equal(t, want, status)
		if want != "unchanged" {
			require.Nil(t, raw)
		}
	}
	t.Run("close grant refusal", func(t *testing.T) {
		cfg.Sources["reports"] = config.FileEvidenceSource{ResolverURL: srv.URL, ProjectUIDs: []string{moved}}
		_, err := captureFileReference(t.Context(), cfg, db.FileEvidenceRef{Source: "reports", Path: "a"}, "origin", original, 4)
		require.ErrorContains(t, err, "grant")
		cfg.Sources["reports"] = source
	})
	verify("origin", "unchanged")
	// A merge rewrites event ownership to the target project. The close-time
	// grant must still be checked independently of that rewritten association.
	cfg.Sources["reports"] = config.FileEvidenceSource{ResolverURL: srv.URL, ProjectUIDs: []string{moved}}
	status, raw := verifyFileReference(t.Context(), cfg, ref, "origin", moved, false, 4)
	require.Equal(t, "unreachable", status)
	require.Nil(t, raw)
	for _, grant := range []string{original, moved} {
		cfg.Sources["reports"] = config.FileEvidenceSource{ResolverURL: srv.URL, ProjectUIDs: []string{grant}}
		verify("origin", "unreachable")
	}
	cfg.Sources["reports"] = config.FileEvidenceSource{Root: t.TempDir()}
	verify("origin", "unreachable")
	cfg.Sources["reports"] = source
	ref.ResolverID = resolverID(srv.URL+"/different", original)
	verify("origin", "unreachable")
	ref.ResolverID = ""
	verify("origin", "unreachable")
	require.EqualValues(t, 1, calls.Load())
}

func TestFileEvidenceResolverIDV1Vectors(t *testing.T) {
	for _, tc := range []struct{ raw, id string }{
		{" HTTPS://Example.COM:443/read/ ", "v1:a40fbec1c249ae8c0108e2aa04421bb29510daa29b3a3f90a47c05487f83aa13"},
		{"https://example.com/a%2Fb", "v1:00e57ef103327bd3c1cbec7c99e46518c26ddcd93893f7be082e4cf460ab5e00"},
		{"http://127.0.0.1:8080/read", "v1:998852742307d87f75a9054bf478fba26671ca7ea32f881aa47556b23467617a"},
	} {
		endpoint, err := (config.FileEvidenceSource{ResolverURL: tc.raw}).ResolverEndpoint()
		require.NoError(t, err)
		assert.Equal(t, tc.id, resolverID(endpoint, "01ARZ3NDEKTSV4RRFFQ69G5FAV"))
	}
}
