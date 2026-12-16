package db

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSelectReadyGrowsPrefix(t *testing.T) {
	var limits []int
	var tried []int64
	issues := []Issue{{ID: 1}, {ID: 2}, {ID: 3}}
	err := SelectReady(t.Context(), func(limit int) ([]Issue, error) {
		limits = append(limits, limit)
		return issues[:min(limit, len(issues))], nil
	}, func(i Issue) (bool, error) {
		tried = append(tried, i.ID)
		return false, nil
	})
	require.NoError(t, err)
	require.Equal(t, []int{1, 2, 4}, limits)
	require.Equal(t, []int64{1, 2, 3}, tried)
}
