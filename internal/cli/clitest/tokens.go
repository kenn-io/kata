package clitest

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/safefileio"
)

// ExtractTokenPlaintext returns the token that `kata tokens create` printed.
func ExtractTokenPlaintext(t *testing.T, out string) string {
	t.Helper()
	for line := range strings.SplitSeq(out, "\n") {
		if token, ok := strings.CutPrefix(line, "token="); ok {
			require.NotEmpty(t, token)
			require.True(t, strings.HasPrefix(token, "kata_"), "plaintext line %q", line)
			return token
		}
	}
	t.Fatalf("missing token= line in output:\n%s", out)
	return ""
}

// PrivateTokenFilePath returns a token file path in an owner-only folder.
func PrivateTokenFilePath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, safefileio.EnsurePrivateDir(dir))
	return filepath.Join(dir, "worker.token")
}
