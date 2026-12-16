package daemon

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUIHistoryTargetsAffectETag(t *testing.T) {
	old, err := makeUIETag("history", 1, uiPolicy{HistoryTargets: []string{"https://old.example"}})
	require.NoError(t, err)
	current, err := makeUIETag("history", 1, uiPolicy{HistoryTargets: []string{"https://new.example"}})
	require.NoError(t, err)
	require.NotEqual(t, old, current)
}
