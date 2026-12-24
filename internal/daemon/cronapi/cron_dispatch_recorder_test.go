package cronapi_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/sweep"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

type failingRecurringStore struct {
	db.Storage
	calls int
}

func (s *failingRecurringStore) DispatchRecurringCron(ctx context.Context, in db.DispatchRecurringCronIn) (db.DispatchRecurringCronOut, error) {
	s.calls++
	if s.calls == 2 {
		return db.DispatchRecurringCronOut{Reason: cron.DispatchError}, errors.New("second batch failed")
	}
	return s.Storage.DispatchRecurringCron(ctx, in)
}

func nativeDispatchJob(t *testing.T, store db.Storage, projectID int64) db.CronJob {
	t.Helper()
	parent, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: projectID, Title: "Recurring commitment", Author: "operator"})
	require.NoError(t, err)
	job, _, err := store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: projectID, Name: "Review", Actor: "operator", Definition: cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 60}, Action: cron.Action{Kind: "notify", Recipient: "operator"}, Issue: &cron.IssuePolicy{Kind: "per-run", ParentUID: parent.UID, Title: "Review"}, Overlap: "allow", Catchup: "all"}})
	require.NoError(t, err)
	return job
}

func TestCronSweeperRetainsCommittedBatchBeforeLaterError(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	p, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	job := nativeDispatchJob(t, env.DB, p.ID)

	r := httpd.NewCronDispatchRecorder()
	sink := &daemontest.CaptureHookSink{}
	s := sweep.NewDueNotificationSweeper(&failingRecurringStore{Storage: env.DB}, httpd.NewEventPublisher(httpd.NewEventBroadcaster(), sink), "UTC")
	s.CronRecorder = r
	require.ErrorContains(t, s.RunOnce(ctx, time.Now().Add(61*time.Minute)), "second batch failed")
	require.Len(t, sink.Events, 51)
	require.Equal(t, cron.DispatchError, recorderLast(r, p.ID, job.UID).Reason)
}

// Cancellation after commit cannot erase a batch's observation, and shutdown
// cancellation must not overwrite it with a diagnostic error.
func TestCronRecorderKeepsCommitAfterCallerCancellation(t *testing.T) {
	r := httpd.NewCronDispatchRecorder()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c := db.RecurringCronCandidate{ProjectID: 1, JobUID: "job"}
	r.Record(ctx, c, db.DispatchRecurringCronOut{Reason: cron.DispatchDelivered, Delivered: 2}, nil, time.Now())
	r.Record(ctx, c, db.DispatchRecurringCronOut{Reason: cron.DispatchError}, context.Canceled, time.Now())
	last := recorderLast(r, 1, "job")
	require.Equal(t, cron.DispatchDelivered, last.Reason)
	require.Equal(t, 2, last.Delivered)
}

func recorderLast(r *httpd.CronDispatchRecorder, projectID int64, jobUID string) *api.CronDispatchDecision {
	last, _ := r.Last(projectID, jobUID)
	return last
}

func TestCronRecorderLastNonIdleSurvivesIdle(t *testing.T) {
	r := httpd.NewCronDispatchRecorder()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := db.RecurringCronCandidate{ProjectID: 1, JobUID: "job"}
	r.Record(t.Context(), c, db.DispatchRecurringCronOut{Reason: cron.DispatchError}, errors.New("local-private-detail"), now)
	errorLast, _ := r.Last(1, "job")
	require.NotContains(t, errorLast.Detail, "local-private-detail")
	errorLast.Reason = cron.DispatchIdle
	errorLast, _ = r.Last(1, "job")
	require.Equal(t, cron.DispatchError, errorLast.Reason, "error lookups return copies")
	r.Record(t.Context(), c, db.DispatchRecurringCronOut{Reason: cron.DispatchIdle}, nil, now.Add(time.Minute))
	last, nonIdle := r.Last(1, "job")
	require.Equal(t, cron.DispatchIdle, last.Reason)
	last.Reason = cron.DispatchError
	last, _ = r.Last(1, "job")
	require.Equal(t, cron.DispatchIdle, last.Reason, "latest lookups also return copies")
	require.Equal(t, cron.DispatchError, nonIdle.Reason)
	require.NotContains(t, nonIdle.Detail, "local-private-detail")
	nonIdle.Reason = cron.DispatchIdle
	_, nonIdle = r.Last(1, "job")
	require.Equal(t, cron.DispatchError, nonIdle.Reason, "lookups return copies")
	last, nonIdle = r.Last(2, "job")
	require.Nil(t, last)
	require.Nil(t, nonIdle)
}
