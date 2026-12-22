package shellquote

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRepinProject(t *testing.T) {
	require.Equal(t, "review-notes", RepinProject("review-notes"))
	require.Equal(t, `"review,"`, RepinProject("review,"))
	require.Equal(t, `"=ls"`, RepinProject("=ls"))
	require.Equal(t, `"R&D (Montréal)"`, RepinProject("R&D (Montréal)"))
	for _, r := range "\"$`\\%!“”„" {
		name := "review & notes" + string(r)
		require.Equal(t, "'"+name+"'", RepinProject(name))
	}
}
