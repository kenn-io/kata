package crondb

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

func TestCronRequestFreshness(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		delta time.Duration
		want  error
	}{
		{-30 * time.Second, nil}, {-30*time.Second - time.Millisecond, db.ErrCronRequestExpired}, {5 * time.Second, nil}, {5*time.Second + time.Millisecond, cron.ErrInvalid}, {0, nil},
	} {
		id, e := uid.FromTime(now.Add(tc.delta))
		require.NoError(t, e)
		e = validateCronRequestFreshness(id, now)
		if tc.want == nil {
			require.NoError(t, e)
		} else {
			require.ErrorIs(t, e, tc.want)
		}
	}
}
