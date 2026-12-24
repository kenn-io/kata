package testenv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
)

// FederationSigning creates a verifier and its matching spoke key file.
func FederationSigning(t *testing.T, base, keyID string) (*federationsigning.Verifier, string) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700)) //nolint:gosec // G302: the key file rules refuse group-writable folders
	key := filepath.Join(dir, "spoke signing.key")
	require.NoError(t, atomicfile.WriteFile(key, []byte(strings.Repeat("k", 64)), atomicfile.WithPrivate()))
	state := filepath.Join(dir, "replay.state")
	require.NoError(t, federationsigning.InitializeReplayState(state))
	keys := []signingpolicy.Key{{KeyID: keyID, KeyFile: key, EnrollmentID: 1}}
	verifier, err := federationsigning.NewVerifier(base, keys, state)
	require.NoError(t, err)
	verifier.SkipStartupForTest()
	t.Cleanup(func() { require.NoError(t, verifier.Close()) })
	return verifier, key
}
