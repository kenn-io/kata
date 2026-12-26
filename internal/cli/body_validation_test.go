package cli

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveBodyOversizedFileReturnsValidationNamingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.txt")
	require.NoError(t, os.WriteFile(path, make([]byte, maxBodyFileBytes+1), 0o600))

	_, err := ResolveBody(BodySources{File: path, FileSet: true}, nil)
	var cliErr *Error
	require.ErrorAs(t, err, &cliErr)
	assert.Equal(t, KindValidation, cliErr.Kind)
	assert.Equal(t, ExitValidation, cliErr.ExitCode)
	assert.Contains(t, cliErr.Message, strconv.Quote(path))
}

func TestResolveBodyOversizedStdinReturnsValidation(t *testing.T) {
	_, err := ResolveBody(BodySources{Stdin: true}, strings.NewReader(strings.Repeat("a", maxBodyFileBytes+1)))
	var cliErr *Error
	require.ErrorAs(t, err, &cliErr)
	assert.Equal(t, KindValidation, cliErr.Kind)
	assert.Equal(t, ExitValidation, cliErr.ExitCode)
}

func TestStatus413MapsToValidationError(t *testing.T) {
	assert.Equal(t, KindValidation, KindForStatus(http.StatusRequestEntityTooLarge))
	assert.Equal(t, ExitValidation, mapStatusToExit(http.StatusRequestEntityTooLarge, "body_too_large"))
}
