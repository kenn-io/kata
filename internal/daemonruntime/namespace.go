// Package daemonruntime holds the daemon runtime contract that the daemon and
// its clients share: per-storage namespaces, runtime-record liveness, process
// signals, the listen-address policy, and web endpoint headers. It must stay
// free of storage, server, and connector dependencies so client-only programs
// can discover a daemon without linking it.
package daemonruntime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/lazyre"
)

var storageIDPattern = lazyre.New(`^[0-9a-f]{12}$`)

// Namespace bundles per-dbhash directories used by daemon runtime files and
// (on Unix) the listening socket.
type Namespace struct {
	// DBHash is the 12-char hash of the resolved DB path.
	DBHash string
	// DataDir is <KataHome>/runtime/<dbhash>.
	DataDir string
	// SocketDir is <XDG_RUNTIME_DIR>/kata/<dbhash> or a TMPDIR fallback.
	SocketDir string
}

// NewNamespace resolves directories from $KATA_HOME, the effective DB DSN
// (via config.KataDSN), $XDG_RUNTIME_DIR, and $TMPDIR. Directories are not
// created — call EnsureDirs at startup.
func NewNamespace() (*Namespace, error) {
	dbPath, err := config.KataDSN(context.Background())
	if err != nil {
		return nil, fmt.Errorf("resolve kata DSN: %w", err)
	}
	dataRoot, err := config.RuntimeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve runtime dir: %w", err)
	}
	pgConfig, err := config.KataPostgresStorageConfig(context.Background())
	if err != nil {
		return nil, fmt.Errorf("resolve postgres storage config: %w", err)
	}
	hash := config.StorageHash(dbPath, pgConfig.Schema)

	socketDir := socketParent(hash)

	return &Namespace{
		DBHash:    hash,
		DataDir:   dataRoot,
		SocketDir: socketDir,
	}, nil
}

// TypedDataDir is the folder beside dataDir named by the hash of the SQLite
// database path as typed. Daemons and apps built before links were followed
// use it for runtime records. It is empty for PostgreSQL and when following
// links doesn't change the hash.
func TypedDataDir(dataDir, dsn string) string {
	if config.IsPostgresDSN(dsn) {
		return ""
	}
	typed := config.TypedDBHash(dsn)
	if typed == config.DBHash(dsn) {
		return ""
	}
	return filepath.Join(filepath.Dir(dataDir), typed)
}

// socketParent returns the per-dbhash socket directory, preferring
// $XDG_RUNTIME_DIR and falling back to $TMPDIR (or os.TempDir) under
// kata-<userTag>/<dbhash>. userTag is the numeric uid on Unix and a
// sanitized username on Windows (where Getuid is meaningless).
func socketParent(dbhash string) string {
	if v := os.Getenv("XDG_RUNTIME_DIR"); v != "" {
		return filepath.Join(v, "kata", dbhash)
	}
	tmp := os.Getenv("TMPDIR")
	if tmp == "" {
		tmp = os.TempDir()
	}
	return filepath.Join(tmp, "kata-"+userTag(), dbhash)
}

// EnsureDirs materializes DataDir (0700) and SocketDir (0700).
func (n *Namespace) EnsureDirs() error {
	if err := os.MkdirAll(n.DataDir, 0o700); err != nil {
		return fmt.Errorf("mkdir data dir: %w", err)
	}
	if err := os.MkdirAll(n.SocketDir, 0o700); err != nil {
		return fmt.Errorf("mkdir socket dir: %w", err)
	}
	return nil
}

// NewNamespaceForHome derives a selected profile namespace without consulting
// the current home's storage configuration or creating directories.
func NewNamespaceForHome(home, storageID string) (*Namespace, error) {
	if !filepath.IsAbs(home) || !storageIDPattern.MatchString(storageID) {
		return nil, fmt.Errorf("local profile namespace requires an absolute home and a valid storage identity")
	}
	return &Namespace{DBHash: storageID, DataDir: filepath.Join(home, "runtime", storageID), SocketDir: socketParent(storageID)}, nil
}
