package tui

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

// The terminal `/` filter ignores case and accents as search does, and keeps
// letters that a mark turns into another letter apart.
func TestTerminalSearchFilterFoldsAccents(t *testing.T) {
	issue := tuiclient.Issue{Title: "Müller Зайка"}
	assert.True(t, matchesSearchTerm(issue, "muller"))
	assert.False(t, matchesSearchTerm(issue, "и"))
}
