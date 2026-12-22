package shellquote

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestQuoteProjectNames(t *testing.T) {
	require.Equal(t, `-- "-example project"`, Operand("-example project"))
	require.Equal(t, "review-notes", Quote("review-notes"))
	require.Equal(t, `"review,"`, Quote("review,"))
	require.Equal(t, `"=ls"`, Quote("=ls"))
	require.Equal(t, `"R&D (Montréal)"`, Quote("R&D (Montréal)"))
	for _, r := range "\"$`\\%!“”„" {
		name := "review & notes" + string(r)
		require.Equal(t, "'"+name+"'", Quote(name))
	}
}
