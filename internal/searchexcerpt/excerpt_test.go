package searchexcerpt

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestExcerptKeepsMatchAfterLongContext(t *testing.T) {
	prefix := strings.Repeat("supercalifragilisticexpialidociousword ", 8)
	excerpt := Excerpt("needle", prefix+"needle useful context after the match")

	assert.Contains(t, excerpt, "needle")
	assert.LessOrEqual(t, len([]rune(excerpt)), agentSearchExcerptLimit)
}

func TestExcerptSplitsQueryPunctuationLikeSearch(t *testing.T) {
	prefix := strings.Repeat("prefix ", 30)
	excerpt := Excerpt("foo-bar", prefix+"foo bar useful context")

	assert.Contains(t, excerpt, "foo bar useful context")
}

func TestExcerptDoesNotMatchInsideAnotherToken(t *testing.T) {
	body := "catalog " + strings.Repeat("filler ", 30) + "log useful context"
	excerpt := Excerpt("log", body)

	assert.Contains(t, excerpt, "log useful context")
}

func TestExcerptFoldsDiacriticsLikeSearch(t *testing.T) {
	prefix := strings.Repeat("prefix ", 30)

	assert.Contains(t, Excerpt("cafe", prefix+"café useful context"), "café useful context")
	assert.Contains(t, Excerpt("café", prefix+"cafe useful context"), "cafe useful context")
	assert.Contains(t, Excerpt("strasse", prefix+"Straße useful context"), "Straße useful context")
	assert.NotContains(t, Excerpt("заика", prefix+"Зайка useful context"), "Зайка")
	assert.Contains(t, Excerpt("２０２４", prefix+"release 2024 useful context"), "release 2024 useful context")
	assert.NotContains(t, Excerpt("２０２４", prefix+"x2024z useful context"), "x2024z")
}

func TestExcerptMixedCaseUnspaced(t *testing.T) {
	body := strings.Repeat("前", 200) + "配送ABC方式確認"
	assert.Contains(t, Excerpt("配送abc", body), "配送ABC")
}

func TestExcerptSkipsPartialPhrase(t *testing.T) {
	for _, phrase := range []string{"config.timeout", "config timeout"} {
		body := "config and timeout " + strings.Repeat("filler ", 30) + phrase
		assert.Contains(t, Excerpt("config.timeout", body), phrase)
	}
}

func TestExcerptSplitsQueryListsLikeSearch(t *testing.T) {
	body := strings.Repeat("prefix ", 30) + "amber useful context zephyr"
	for _, query := range []string{"amber,zephyr", "amber，zephyr", "amber;zephyr"} {
		assert.Contains(t, Excerpt(query, body), "amber useful context")
	}
}

func TestExcerptKeepsAccentedLettersWholeAtBothEnds(t *testing.T) {
	// Each "é" is a letter and a combining accent, two code points.
	accented := func(n int) string { return strings.Repeat("e\u0301", n) }

	assert.Equal(t, "a"+accented(77)+" …", Excerpt("", "a"+accented(120)), "end")
	assert.Equal(t, "… "+accented(74)+"-needle", Excerpt("needle", "x"+accented(150)+"-needle"), "start")
}
