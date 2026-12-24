package issueapi

import (
	"os"
	"path/filepath"
	"runtime"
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
		_, err := captureLocalFileEvidence(t.Context(), cfg, db.FileEvidenceRef{Source: "docs", Path: "escape.txt"}, "inst-1", db.MaxFileEvidenceBytes)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid-file")
	}

	// Size cap rejects files exceeding maxBytes using a small fixture.
	_, err := captureLocalFileEvidence(t.Context(), cfg, db.FileEvidenceRef{Source: "docs", Path: "small.txt"}, "inst-1", 8)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "too-large")

	// Foreign origin never touches local disk even when the alias and file exist.
	foreignRef := db.FreezeFileEvidence(db.FileEvidenceRef{Source: "docs", Path: "small.txt"}, "other-daemon", []byte("1234567890"), true)
	status, content := verifyLocalFileEvidence(t.Context(), cfg, foreignRef, "local-daemon", db.MaxFileEvidenceBytes)
	assert.Equal(t, "foreign-origin", status)
	assert.Nil(t, content)

	// Unconfigured source is refused at capture time.
	_, err = captureLocalFileEvidence(t.Context(), cfg, db.FileEvidenceRef{Source: "missing", Path: "small.txt"}, "inst-1", db.MaxFileEvidenceBytes)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not configured")
}
