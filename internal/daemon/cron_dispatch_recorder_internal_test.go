package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

func TestCronRecorderLogKeepsOnlyTheMostRecentEntries(t *testing.T) {
	r := NewCronDispatchRecorder()
	r.logCap = 2
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 3 {
		r.Record(t.Context(), db.RecurringCronCandidate{ProjectID: 1, JobUID: "job"}, db.DispatchRecurringCronOut{Reason: cron.DispatchDelivered, Delivered: 1}, nil, start.Add(time.Duration(i)*time.Minute))
	}
	log := r.Log()
	require.Len(t, log, 2)
	require.Equal(t, start.Add(time.Minute), log[0].Decision.At)
	require.Equal(t, start.Add(2*time.Minute), log[1].Decision.At)
}
