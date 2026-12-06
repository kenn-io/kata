package lazyre_test

import (
	"sync"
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

// Package-level expressions are shared by every goroutine of the daemon, so
// the first uses can race; run with -race to catch an unsynchronised compile.
func TestConcurrentFirstUseSeesOneCompiledExpression(t *testing.T) {
	re := lazyre.New(`[a-z]+-\d+`)
	const goroutines = 32
	got := make([]string, goroutines)
	var wg sync.WaitGroup
	for i := range goroutines {
		wg.Go(func() { got[i] = re.FindString("ticket abc-12 open") })
	}
	wg.Wait()
	for i, g := range got {
		assert.Equal(t, "abc-12", g, "goroutine %d", i)
	}
}
