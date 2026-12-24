package setupcmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
)

func TestAgentContractHookNonUTF8SourceReturnsValidationError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invalid.txt")
	require.NoError(t, os.WriteFile(path, []byte{0xff, 0xfe, 0xfd}, 0o600))

	_, err := readAgentContractSource(path, true)
	var cliErr *cli.Error
	require.ErrorAs(t, err, &cliErr)
	assert.Equal(t, cli.KindValidation, cliErr.Kind)
	assert.Equal(t, cli.ExitValidation, cliErr.ExitCode)
	assert.Contains(t, cliErr.Message, "not valid UTF-8")
}
