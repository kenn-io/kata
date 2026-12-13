//go:build unix

package credentialfile

import (
	"io/fs"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRootSecretExposure(t *testing.T) {
	for _, tc := range []struct {
		file, dir fs.FileMode
		exposed   bool
	}{
		{0o644, 0o755, true},
		{0o440, 0o750, true},
		{0o444, 0o700, false},
		{0o400, 0o755, false},
	} {
		assert.Equal(t, tc.exposed, rootSecretExposed(tc.file, tc.dir), "file %o in folder %o", tc.file, tc.dir)
	}
}
