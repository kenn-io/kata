package issuecmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/testfix/checklist"
)

func TestChecklistUnknownActionIsUsageError(t *testing.T) {
	dir := clitest.SetupKataEnv(t)
	out, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--workspace", dir, "checklist", "check", "abc4", checklist.ID, "--agent")
	require.Error(t, err)
	assert.Equal(t, cli.ExitUsage, cli.ExitCodeForErr(err, cli.RunEEntered))
	assert.Empty(t, out)
	assert.Contains(t, stderr, "usage")
	assert.Contains(t, stderr, "check")

	out, _, err = clitest.ExecuteRootCapture(t, t.Context(), "--workspace", dir, "checklist")
	require.NoError(t, err)
	assert.Contains(t, out, "kata checklist")
}

func TestChecklistValidatesBeforeLookup(t *testing.T) {
	d := clitest.NewFakeDaemon(t)
	for _, tc := range []struct{ action, value, message string }{
		{"add", "  ", "blank"},
		{"done", "01arz3ndektsv4rrffq69g5fav", "uppercase Crockford"},
	} {
		_, _, err := d.Run("--project", "example-project", "checklist", tc.action, "abc4", tc.value)
		assert.Equal(t, cli.KindValidation, clitest.RequireCLIError(t, err, cli.ExitValidation).Kind)
		assert.ErrorContains(t, err, tc.message)
	}
	assert.Empty(t, d.Requests("POST", "/api/v1/projects/resolve"))
}
