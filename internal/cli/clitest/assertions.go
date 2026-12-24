package clitest

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli"
)

// AssertNoFederationInternals fails the test when output names a federation
// concept that ordinary users should not see.
func AssertNoFederationInternals(t *testing.T, out string, msgAndArgs ...any) {
	t.Helper()
	lower := strings.ToLower(out)
	for _, forbidden := range []string{
		"federation",
		"enrollment",
		"enrollments",
		"hlc",
		"origin_instance_uid",
		"push",
		"pull",
		"hidden setup",
	} {
		assert.NotContains(t, lower, forbidden, msgAndArgs...)
	}
}

// AssertCLIErrorMatches compares the fields of a CLI error that callers depend
// on.
func AssertCLIErrorMatches(t *testing.T, err error, want *cli.Error) {
	t.Helper()
	ce := RequireCLIError(t, err, want.ExitCode)
	assert.Equal(t, want.Kind, ce.Kind)
	assert.Equal(t, want.Code, ce.Code)
	assert.Equal(t, want.Message, ce.Message)
	assert.Equal(t, want.Hint, ce.Hint)
}
