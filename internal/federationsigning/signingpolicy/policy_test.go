package signingpolicy

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/secretref"
)

// privateTempDir is a temp dir that passes the key file folder checks under any umask.
func privateTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700)) //nolint:gosec // G302: a directory needs its execute bit
	return dir
}

func TestSourceLoadsOwnerOnlyKeyFile(t *testing.T) {
	path := filepath.Join(privateTempDir(t), "signing.key")
	secret := strings.Repeat("k", 64)
	require.NoError(t, os.WriteFile(path, []byte(secret), 0600))

	got, err := (Source{KeyID: "key-a", KeyFile: path}).Load()
	require.NoError(t, err)
	require.Equal(t, []byte(secret), got)
}

func TestSourceLoadsRelativeKeyFile(t *testing.T) {
	t.Chdir(privateTempDir(t))
	secret := strings.Repeat("k", 64)
	require.NoError(t, os.WriteFile("signing.key", []byte(secret), 0600))

	got, err := (Source{KeyID: "key-a", KeyFile: "signing.key"}).Load()
	require.NoError(t, err)
	require.Equal(t, []byte(secret), got)
}

func TestSourceLoadsBinaryKeyWithNULByte(t *testing.T) {
	path := filepath.Join(privateTempDir(t), "signing.key")
	secret := []byte(strings.Repeat("k", 64))
	secret[32] = 0
	require.NoError(t, os.WriteFile(path, secret, 0600))

	got, err := (Source{KeyID: "key-a", KeyFile: path}).Load()
	require.NoError(t, err)
	require.Equal(t, secret, got)
}

func TestSourceTellsMissingKeyFileFromBadOne(t *testing.T) {
	home := privateTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, keyFile := range []string{filepath.Join(home, "missing.key"), "~/missing.key"} {
		_, err := (Source{KeyID: "key-a", KeyFile: keyFile}).Load()
		require.ErrorIs(t, err, ErrKeyRejected, keyFile)
	}
	secret := strings.Repeat("k", 64)
	require.NoError(t, secretref.WriteFile("~/signing.key", secret))
	got, err := (Source{KeyID: "key-a", KeyFile: "~/signing.key"}).Load()
	require.NoError(t, err)
	require.Equal(t, []byte(secret), got)
}

func TestSourceRejectsNonRegularKeyFile(t *testing.T) {
	dir := t.TempDir()

	got, err := (Source{KeyID: "key-a", KeyFile: dir}).Load()
	require.ErrorIs(t, err, ErrKey)
	require.Nil(t, got)
}

func TestSourceRejectsKeyFileReadableByOthersOnUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix file permission contract")
	}
	path := filepath.Join(privateTempDir(t), "signing.key")
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("k", 64)), 0600))
	require.NoError(t, os.Chmod(path, 0644)) // #nosec G302 -- intentionally makes the test key readable to prove rejection.

	got, err := (Source{KeyID: "key-a", KeyFile: path}).Load()
	require.ErrorIs(t, err, ErrKey)
	require.ErrorContains(t, err, "trusted ownership, permissions and parents")
	require.NotContains(t, err.Error(), path)
	require.Nil(t, got)
}

func TestValidatePolicyRejectsSharedSecrets(t *testing.T) {
	t.Setenv("TEST_SHARED_SIGNING_KEY", strings.Repeat("k", 64))
	keys := []Key{
		{KeyID: "key-a", KeyEnv: "TEST_SHARED_SIGNING_KEY", EnrollmentID: 1},
		{KeyID: "key-b", KeyEnv: "TEST_SHARED_SIGNING_KEY", EnrollmentID: 2},
	}
	require.ErrorIs(t, ValidatePolicy("https://hub.example", keys), ErrSharedSecret)
}

func TestCheckDistinctSecrets(t *testing.T) {
	secret := strings.Repeat("k", 64)
	now := time.Unix(1000, 0)
	for _, tc := range []struct {
		name    string
		files   bool
		expired bool
	}{
		{name: "environment equal"},
		{name: "equal files at different paths", files: true},
		{name: "expired duplicate", expired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_SHARED_SIGNING_KEY", secret)
			keys := []Key{
				{KeyID: "key-a", KeyEnv: "TEST_SHARED_SIGNING_KEY"},
				{KeyID: "key-b", KeyEnv: "TEST_SHARED_SIGNING_KEY"},
			}
			var paths []string
			if tc.files {
				for i := range keys {
					keyFile := filepath.Join(privateTempDir(t), "signing.key")
					require.NoError(t, os.WriteFile(keyFile, []byte(secret), 0600))
					keys[i].KeyEnv = ""
					keys[i].KeyFile = keyFile
					paths = append(paths, keyFile)
				}
			}
			if tc.expired {
				keys[1].NotAfter = now.Unix()
			}
			err := CheckDistinctSecrets(keys, now)
			if tc.expired {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrSharedSecret)
			require.ErrorContains(t, err, "key-a")
			require.ErrorContains(t, err, "key-b")
			require.NotContains(t, err.Error(), secret)
			for _, keyFile := range paths {
				require.NotContains(t, err.Error(), keyFile)
			}
		})
	}
}
