package crondb

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestCronRunStatusFinal(t *testing.T) {
	for _, tc := range []struct {
		from, to string
		final    bool
	}{
		{"skipped", "skipped", false},
		{"running", "skipped", true},
		{"skipped", "succeeded", true},
		{"running", "succeeded", false},
	} {
		require.Equal(t, tc.final, db.CronRunStatusFinal(tc.from, tc.to), tc.from+" to "+tc.to)
	}
	value := db.CronRun{Status: "skipped"}
	_, err := continueCronRun(&value, db.CronRun{Status: "running", Revision: 1}, db.ObserveCronRun{ExpectedRevision: 1}, "", "")
	require.ErrorIs(t, err, db.ErrCronConflict)
}
