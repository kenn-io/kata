//go:build unix

package config

import (
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveSecretRefusesWorldReadableRootFile(t *testing.T) {
	// A system file that is root-owned, mode 0644, in a world-readable folder.
	const path = "/etc/passwd"
	info, err := os.Stat(path)
	require.NoError(t, err)
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 || info.Mode().Perm()&0o044 == 0 {
		t.Skip("needs a root-owned world-readable " + path)
	}

	key, _, err := ResolveSecret("", path, "")

	assert.Empty(t, key)
	require.ErrorContains(t, err, "readable by group or others")
	assert.NotContains(t, err.Error(), path)
}
