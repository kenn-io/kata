//go:build windows || !cgo || kata_purego_vector

package vector

import (
	"strings"

	_ "modernc.org/sqlite"     // pure-Go SQLite driver registered as "sqlite"
	_ "modernc.org/sqlite/vec" // registers the sqlite-vec extension for every modernc connection at init
)

func sidecarDiskFull(error) bool { return false }

// Windows, no-cgo and kata_purego_vector builds use modernc's pure-Go
// SQLite driver. Its vector extension registers itself at package init.
const sidecarDriver = "sqlite"

// registerSidecarExtension is a no-op here: importing modernc.org/sqlite/vec
// already loads sqlite-vec into every modernc connection.
func registerSidecarExtension() {}

// sidecarDSN builds the modernc "sqlite" DSN for the sidecar. Connection-local
// settings live here so every pooled connection receives them; ConfigureWAL
// enables WAL separately after fast-mode settings take effect.
func sidecarDSN(path string, fast bool) string {
	pragmas := []string{"_pragma=busy_timeout(5000)"}
	if fast {
		pragmas = append(pragmas,
			"_pragma=synchronous(OFF)",
			"_pragma=temp_store(MEMORY)",
		)
	}
	return path + "?" + strings.Join(pragmas, "&")
}
