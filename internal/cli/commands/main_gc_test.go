package commands

import (
	"os"
	"runtime/metrics"
	"testing"

	"github.com/stretchr/testify/assert"
)

// internal/gctune turns the collector off for package initialisation and
// this package's init turns it back on. Test binaries never call main, so a
// restore placed in main leaves this package's tests without a collector
// until they run out of memory.
func TestPackageInitRestoresTheCollector(t *testing.T) {
	if os.Getenv("GOGC") == "off" {
		t.Skip("GOGC=off keeps the collector off by request")
	}
	s := []metrics.Sample{{Name: "/gc/gogc:percent"}}
	metrics.Read(s)
	percent := int64(s[0].Value.Uint64()) //nolint:gosec // G115: the runtime reports off (-1) as its uint64 bit pattern.
	assert.Positive(t, percent, "GC percent in a kata process after package init")
}
