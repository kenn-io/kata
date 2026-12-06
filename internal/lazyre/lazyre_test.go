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
// (package init), only where regexp.MustCompile would have panicked had it
// run at first use.
func TestNewDefersCompilationToFirstUse(t *testing.T) {
	var re *lazyre.Regexp
	require.NotPanics(t, func() { re = lazyre.New(`(unclosed`) })
	assert.Equal(t, `(unclosed`, re.String())
	assert.Panics(t, func() { re.MatchString("unclosed") })
}

func TestFirstUseCompilesTheGivenPattern(t *testing.T) {
	re := lazyre.New(`^v(\d+)\.(\d+)$`)

	assert.True(t, re.MatchString("v1.25"))
	assert.False(t, re.MatchString("v1.25-rc1"))
	assert.Equal(t, []string{"v1.25", "1", "25"}, re.FindStringSubmatch("v1.25"))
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
