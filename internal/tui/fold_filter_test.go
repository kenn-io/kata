package tui

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The terminal `/` filter ignores case and accents as search does, and keeps
// letters that a mark turns into another letter apart.
func TestTerminalSearchFilterFoldsAccents(t *testing.T) {
	issue := Issue{Title: "Müller Зайка"}
	assert.True(t, matchesSearchTerm(issue, "muller"))
	assert.False(t, matchesSearchTerm(issue, "и"))
}
