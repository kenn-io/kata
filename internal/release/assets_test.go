package release

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAssetNameUsesBareSemver(t *testing.T) {
	assert.Equal(t, "kata_0.5.0_linux_amd64.tar.gz", AssetName("0.5.0", "linux", "amd64"))
	assert.NotContains(t, AssetName("0.5.0", "linux", "amd64"), "v0.5.0")
}

func TestReleaseArchiveNameScriptMatchesAssetName(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch string
	}{
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"darwin", "amd64"},
		{"darwin", "arm64"},
		{"windows", "amd64"},
		{"windows", "arm64"},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			//nolint:gosec // test executes the repository-local script with fixed args.
			cmd := exec.CommandContext(t.Context(), "bash", "../../scripts/release-archive-name.sh", "0.5.0", tc.goos, tc.goarch)
			out, err := cmd.CombinedOutput()
			assert.NoError(t, err, string(out))
			assert.Equal(t, AssetName("0.5.0", tc.goos, tc.goarch), strings.TrimSpace(string(out)))
		})
	}
}
