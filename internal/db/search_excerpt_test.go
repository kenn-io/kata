package db

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSearchCommentExcerptWithoutMarkerStartsAtBeginning(t *testing.T) {
	input := "beginning " + strings.Repeat("middle ", 30) + "ending"
	assert.Equal(t, strings.TrimSpace(string([]rune(input)[:160])), SearchCommentExcerpt(input))
}
