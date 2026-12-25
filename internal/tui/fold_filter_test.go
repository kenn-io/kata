package tui

import (
	"testing"

	"charm.land/bubbles/v2/textinput"
	"github.com/stretchr/testify/assert"
)

// The terminal filters ignore case and accents as search does.
func TestTerminalFiltersFoldAccents(t *testing.T) {
	issue := Issue{Title: "Müller Зайка"}
	assert.True(t, matchesSearchTerm(issue, "muller"))

	owner := "Müller"
	issue.Owner = &owner
	assert.True(t, matchesFilter(issue, ListFilter{Owner: "muller"}))
	assert.False(t, matchesFilter(issue, ListFilter{Owner: "mull"}))

	assert.True(t, cronMatches("Müller Зайка", "muller"))

	labels := []LabelCount{{Label: "Müller"}, {Label: "Зайка"}}
	assert.Equal(t, labels[:1], filterSuggestions(labels, "mul"))

	choices := func(query string) int {
		filter := textinput.New()
		filter.SetValue(query)
		move := moveState{filter: filter, projects: []ProjectSummary{{Name: "Müller"}, {Name: "Зайка"}}}
		return len(move.choices())
	}
	assert.Equal(t, 1, choices("muller"))
}
