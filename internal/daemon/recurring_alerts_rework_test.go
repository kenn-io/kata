package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

type repeatingFailureStore struct {
	db.Storage
	calls int
}

func (s *repeatingFailureStore) ListCronRequestProjects(context.Context) ([]int64, error) {
	return nil, nil
}
func (s *repeatingFailureStore) EnsureScheduledReachedFloor(_ context.Context, now time.Time) (time.Time, error) {
	return now, nil
}
func (s *repeatingFailureStore) ListDueNotificationIssueIDs(context.Context, time.Time) ([]int64, error) {
	return nil, nil
}
func (s *repeatingFailureStore) ListRecurringCronJobs(context.Context, string, int) ([]db.RecurringCronCandidate, error) {
	return []db.RecurringCronCandidate{{ProjectID: 1, JobUID: "job"}}, nil
}
func (s *repeatingFailureStore) DispatchRecurringCron(context.Context, db.DispatchRecurringCronIn) (db.DispatchRecurringCronOut, error) {
	s.calls++
	return db.DispatchRecurringCronOut{Reason: cron.DispatchError}, errors.New("dispatch failure")
}
func TestRecurringAlertsEverySweep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &repeatingFailureStore{}
		recorder := NewCronDispatchRecorder(filepath.Join(t.TempDir(), "dispatch.jsonl"))
		t.Cleanup(func() { require.NoError(t, recorder.Close()) })
		sweeper := NewDueNotificationSweeper(store, EventPublisher{}, "UTC")
		sweeper.CronRecorder = recorder
		sweeper.Interval = time.Millisecond
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		alerts := 0
		sweeper.OnError = func(error) {
			alerts++
			if alerts == 2 {
				cancel()
			}
		}
		require.ErrorIs(t, sweeper.Run(ctx), context.Canceled)
		require.Equal(t, 2, alerts)
		require.Equal(t, 2, store.calls)
	})
}
