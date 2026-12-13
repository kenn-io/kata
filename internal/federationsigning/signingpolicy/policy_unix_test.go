//go:build unix

package signingpolicy

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestSourceRejectsFIFOWithoutBlocking(t *testing.T) {
	fifo := filepath.Join(privateTempDir(t), "signing.key")
	require.NoError(t, unix.Mkfifo(fifo, 0600))

	done := make(chan error, 1)
	go func() {
		_, err := (Source{KeyID: "k", KeyFile: fifo}).Load()
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrKey)
	case <-time.After(3 * time.Second):
		t.Fatal("Load blocked on FIFO")
	}
}

func TestSourceResolvesDotDotAfterSymlinkInRelativeKeyFile(t *testing.T) {
	work := privateTempDir(t)
	other := privateTempDir(t)
	require.NoError(t, os.Mkdir(filepath.Join(other, "sub"), 0700))
	require.NoError(t, os.Symlink(filepath.Join(other, "sub"), filepath.Join(work, "link")))
	secret := []byte(strings.Repeat("a", 64))
	require.NoError(t, os.WriteFile(filepath.Join(other, "key"), secret, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(work, "key"), []byte(strings.Repeat("b", 64)), 0600))
	t.Chdir(work)

	got, err := (Source{KeyID: "key-a", KeyFile: "link/../key"}).Load()
	require.NoError(t, err)
	require.Equal(t, secret, got)
}

func TestSourceRefusesWorldReadableRootKeyFile(t *testing.T) {
	// A system file that is root-owned, mode 0644, in a world-readable folder.
	const path = "/etc/passwd"
	info, err := os.Stat(path)
	require.NoError(t, err)
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 || info.Mode().Perm()&0o044 == 0 {
		t.Skip("needs a root-owned world-readable " + path)
	}

	_, err = (Source{KeyID: "k", KeyFile: path}).Load()

	require.ErrorIs(t, err, ErrKey)
	require.ErrorContains(t, err, "readable by group or others")
	require.NotContains(t, err.Error(), path)
}
