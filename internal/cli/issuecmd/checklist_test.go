package issuecmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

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
