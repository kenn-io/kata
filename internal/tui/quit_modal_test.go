package tui

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOverlayModalKeepsEmojiWholeAtBothEdges(t *testing.T) {
	// Each emoji is several code points drawn as one two-column character.
	const coder = "\U0001F469\u200d\U0001F4BB"

	assert.Equal(t, "ab MM cd", overlayModal("ab"+coder+coder+"cd", " MM ", 8, 1), "whole on each side")
	assert.Equal(t, "a MMMM d", overlayModal("a"+coder+"bc"+coder+"d", "MMMM", 8, 1), "edges inside an emoji")
}
