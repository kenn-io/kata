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

func TestAgentContractHookNonRegularSourceReturnsValidationError(t *testing.T) {
	dir := t.TempDir()

	t.Run("absolute path", func(t *testing.T) {
		_, err := readAgentContractSource(dir, true)
		var cliErr *cli.Error
		require.ErrorAs(t, err, &cliErr)
		assert.Equal(t, cli.KindValidation, cliErr.Kind)
		assert.Equal(t, cli.ExitValidation, cliErr.ExitCode)
		assert.Contains(t, cliErr.Message, "must be a regular UTF-8 text file")
	})

	t.Run("relative path", func(t *testing.T) {
		sub := filepath.Join(dir, "subdir")
		require.NoError(t, os.Mkdir(sub, 0o700))
		t.Chdir(dir)

		_, err := readAgentContractSource("subdir", true)
		var cliErr *cli.Error
		require.ErrorAs(t, err, &cliErr)
		assert.Equal(t, cli.KindValidation, cliErr.Kind)
		assert.Equal(t, cli.ExitValidation, cliErr.ExitCode)
		assert.Contains(t, cliErr.Message, "must be a regular UTF-8 text file")
	})
}
