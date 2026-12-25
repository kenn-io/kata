package tui

import (
	"testing"

	"charm.land/bubbles/v2/textinput"
	"github.com/stretchr/testify/assert"
)

// The terminal filters ignore case and accents as search does, and keep
// letters that a mark turns into another letter apart.
func TestTerminalFiltersFoldAccents(t *testing.T) {
	issue := Issue{Title: "Müller Зайка"}
	assert.True(t, matchesSearchTerm(issue, "muller"))
	assert.False(t, matchesSearchTerm(issue, "и"))

	owner := "Müller"
	issue.Owner = &owner
	assert.True(t, matchesFilter(issue, ListFilter{Owner: "muller"}))
	assert.False(t, matchesFilter(issue, ListFilter{Owner: "mull"}))

	assert.True(t, cronMatches("Müller Зайка", "muller"))
	assert.False(t, cronMatches("Müller Зайка", "и"))

	labels := []LabelCount{{Label: "Müller"}, {Label: "Зайка"}}
	assert.Equal(t, labels[:1], filterSuggestions(labels, "mul"))
	assert.Empty(t, filterSuggestions(labels, "заи"))

	choices := func(query string) int {
		filter := textinput.New()
		filter.SetValue(query)
		move := moveState{filter: filter, projects: []ProjectSummary{{Name: "Müller"}, {Name: "Зайка"}}}
		return len(move.choices())
	}
	assert.Equal(t, 1, choices("muller"))
	assert.Equal(t, 0, choices("и"))
}
