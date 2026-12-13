//go:build unix

package credentialfile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// CheckRootExposure refuses a root-owned secret that other local users can
// read. safefileio.OpenSecretFile accepts such a file because only root can
// change it, but it is only private when its folder shuts those users out.
// Its error does not name the path.
func CheckRootExposure(f *os.File, path string) error {
	refused := errors.New("root-owned file is readable by group or others; " +
		"use chmod 600 or a folder without group or other access")
	info, err := f.Stat()
	if err != nil {
		return refused
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return refused
	}
	if stat.Uid != 0 || info.Mode().Perm()&0o077 == 0 {
		return nil
	}
	// The folder that matters holds the file a symlink leads to.
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return refused
	}
	current, err := os.Stat(resolved)
	if err != nil || !os.SameFile(info, current) {
		return refused
	}
	dir, err := os.Stat(filepath.Dir(resolved))
	if err != nil || rootSecretExposed(info.Mode(), dir.Mode()) {
		return refused
	}
	return nil
}

func rootSecretExposed(file, dir fs.FileMode) bool {
	return file.Perm()&0o077 != 0 && dir.Perm()&0o077 != 0
}
