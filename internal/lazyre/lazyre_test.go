package lazyre_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/lazyre"
)

// The point of lazyre is that declaring a package-level expression costs
// nothing until it is used: an invalid pattern must not fail at declaration
// (package init), only at first use, where regexp.MustCompile panics.
func TestNewDefersCompilationToFirstUse(t *testing.T) {
	var re *lazyre.Regexp
	require.NotPanics(t, func() { re = lazyre.New(`(unclosed`) })
	assert.Panics(t, func() { re.MatchString("unclosed") })
}
