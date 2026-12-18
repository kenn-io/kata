package daemon_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon"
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

	r := daemon.NewCronDispatchRecorder()
	sink := &captureHookSink{}
	s := daemon.NewDueNotificationSweeper(&failingRecurringStore{Storage: env.DB}, daemon.NewEventPublisher(daemon.NewEventBroadcaster(), sink), "UTC")
	s.CronRecorder = r
	require.ErrorContains(t, s.RunOnce(ctx, time.Now().Add(61*time.Minute)), "second batch failed")
	require.Len(t, sink.events, 51)
	require.Equal(t, cron.DispatchError, recorderLast(r, p.ID, job.UID).Reason)
}

// Cancellation after commit cannot erase a batch's observation, and shutdown
// cancellation must not overwrite it with a diagnostic error.
func TestCronRecorderKeepsCommitAfterCallerCancellation(t *testing.T) {
	r := daemon.NewCronDispatchRecorder()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c := db.RecurringCronCandidate{ProjectID: 1, JobUID: "job"}
	r.Record(ctx, c, db.DispatchRecurringCronOut{Reason: cron.DispatchDelivered, Delivered: 2}, nil, time.Now())
	r.Record(ctx, c, db.DispatchRecurringCronOut{Reason: cron.DispatchError}, context.Canceled, time.Now())
	last := recorderLast(r, 1, "job")
	require.Equal(t, cron.DispatchDelivered, last.Reason)
	require.Equal(t, 2, last.Delivered)
}

func recorderLast(r *daemon.CronDispatchRecorder, projectID int64, jobUID string) *api.CronDispatchDecision {
	last, _ := r.Last(projectID, jobUID)
	return last
}

func TestCronRecorderLastNonIdleSurvivesIdle(t *testing.T) {
	r := daemon.NewCronDispatchRecorder()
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

func TestCronRecorderLogsDeliveriesSkipsAndReasonChanges(t *testing.T) {
	r := daemon.NewCronDispatchRecorder()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := db.RecurringCronCandidate{ProjectID: 1, JobUID: "job"}
	record := func(reason cron.DispatchReason, delivered int, err error) {
		now = now.Add(time.Minute)
		r.Record(t.Context(), c, db.DispatchRecurringCronOut{Reason: reason, Delivered: delivered}, err, now)
	}
	record(cron.DispatchIdle, 0, nil)
	record(cron.DispatchIdle, 0, nil)
	record(cron.DispatchDelivered, 2, nil)
	record(cron.DispatchDelivered, 1, nil)
	record(cron.DispatchIdle, 0, nil)
	record(cron.DispatchParentClosed, 0, nil)
	record(cron.DispatchParentClosed, 0, nil)
	record(cron.DispatchSkipped, 0, nil)
	record(cron.DispatchSkipped, 0, nil)
	record(cron.DispatchError, 0, errors.New("local-private-detail"))
	var reasons []cron.DispatchReason
	for _, entry := range r.Log() {
		require.Equal(t, int64(1), entry.ProjectID)
		require.Equal(t, "job", entry.JobUID)
		require.NotContains(t, entry.Decision.Detail, "local-private-detail")
		reasons = append(reasons, entry.Decision.Reason)
	}
	require.Equal(t, []cron.DispatchReason{
		cron.DispatchDelivered, cron.DispatchDelivered, cron.DispatchIdle, cron.DispatchParentClosed,
		cron.DispatchSkipped, cron.DispatchSkipped, cron.DispatchError,
	}, reasons)

	// The log keeps the latest 1000 entries, dropping the oldest first.
	firstKept := now.Add(time.Minute)
	//nolint:kennlint // benchtest: exercises the production 1000-entry cap, not a benchmark.
	for range 1000 {
		record(cron.DispatchDelivered, 1, nil)
	}
	log := r.Log()
	require.Len(t, log, 1000)
	require.Equal(t, firstKept, log[0].Decision.At, "the seven older entries are dropped")
	require.Equal(t, now, log[len(log)-1].Decision.At)
}

func TestCronRecorderUnlistStopsCountingJobsOutsideTheListing(t *testing.T) {
	r := daemon.NewCronDispatchRecorder()
	now := time.Now()
	for _, uid := range []string{"a", "b", "c", "d"} {
		r.Record(t.Context(), db.RecurringCronCandidate{ProjectID: 1, JobUID: uid}, db.DispatchRecurringCronOut{Reason: cron.DispatchIdle}, nil, now)
	}
	r.Record(t.Context(), db.RecurringCronCandidate{ProjectID: 1, JobUID: "c"}, db.DispatchRecurringCronOut{Reason: cron.DispatchParentClosed}, nil, now)

	r.Unlist("", []db.RecurringCronCandidate{{ProjectID: 1, JobUID: "a"}, {ProjectID: 1, JobUID: "c"}}, false)
	health := r.Health()
	require.Equal(t, 3, health.Jobs, "a partial page unlists only the missing job inside its range")
	require.Equal(t, map[string]int{"idle": 2, "parent_closed": 1}, health.ByReason)

	r.Unlist("c", nil, true)
	require.Equal(t, 2, r.Health().Jobs, "the final page unlists every missing job after its cursor")
	last, _ := r.Last(1, "d")
	require.NotNil(t, last, "an unlisted job keeps its decisions for --why")

	r.Record(t.Context(), db.RecurringCronCandidate{ProjectID: 1, JobUID: "d"}, db.DispatchRecurringCronOut{Reason: cron.DispatchIdle}, nil, now)
	require.Equal(t, 3, r.Health().Jobs, "a job evaluated again counts again")
}

func TestCronSweeperStopsCountingDisabledJobs(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	p, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	kept := nativeDispatchJob(t, env.DB, p.ID)
	disabled := nativeDispatchJob(t, env.DB, p.ID)

	r := daemon.NewCronDispatchRecorder()
	s := daemon.NewDueNotificationSweeper(env.DB, daemon.NewEventPublisher(daemon.NewEventBroadcaster(), &captureHookSink{}), "UTC")
	s.CronRecorder = r
	require.NoError(t, s.RunOnce(ctx, time.Now()))
	require.Equal(t, 2, r.Health().Jobs)

	definition := disabled.Definition
	definition.Enabled = false
	_, _, err = env.DB.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, UID: disabled.UID, Name: disabled.Name, Actor: "operator", Definition: definition, ExpectedEventUID: disabled.DefinitionEventUID})
	require.NoError(t, err)
	require.NoError(t, s.RunOnce(ctx, time.Now()))
	require.Equal(t, 1, r.Health().Jobs)
	for _, uid := range []string{kept.UID, disabled.UID} {
		last, _ := r.Last(p.ID, uid)
		require.NotNil(t, last, uid)
	}
}

// listedJobsStore lists synthetic recurring jobs in UID order, as the stores
// do, so a sweep can cross the 100-job page boundary without 101 real jobs.
type listedJobsStore struct {
	db.Storage
	uids []string
}

func (s *listedJobsStore) ListRecurringCronJobs(_ context.Context, after string, limit int) ([]db.RecurringCronCandidate, error) {
	var page []db.RecurringCronCandidate
	for _, uid := range s.uids {
		if uid > after && len(page) < limit {
			page = append(page, db.RecurringCronCandidate{ProjectID: 1, JobUID: uid})
		}
	}
	return page, nil
}

func (*listedJobsStore) DispatchRecurringCron(context.Context, db.DispatchRecurringCronIn) (db.DispatchRecurringCronOut, error) {
	return db.DispatchRecurringCronOut{Reason: cron.DispatchParentClosed}, nil
}

func (s *listedJobsStore) remove(uid string) {
	s.uids = slices.DeleteFunc(s.uids, func(listed string) bool { return listed == uid })
}

func TestCronSweeperStopsCountingJobsAcrossListingPages(t *testing.T) {
	store := &listedJobsStore{Storage: testenv.New(t).DB}
	//nolint:kennlint // benchtest: crosses the sweeper's fixed 100-job listing page, not a benchmark.
	for i := range 101 {
		store.uids = append(store.uids, fmt.Sprintf("job-%03d", i))
	}
	r := daemon.NewCronDispatchRecorder()
	s := daemon.NewDueNotificationSweeper(store, daemon.NewEventPublisher(daemon.NewEventBroadcaster(), &captureHookSink{}), "UTC")
	s.CronRecorder = r
	sweep := func() {
		t.Helper()
		require.NoError(t, s.RunOnce(t.Context(), time.Now()))
	}
	sweep()
	sweep()
	require.Equal(t, 101, r.Health().Jobs)

	store.remove("job-100")
	sweep()
	require.Equal(t, 101, r.Health().Jobs, "a full page cannot tell whether later jobs remain")
	sweep()
	require.Equal(t, 100, r.Health().Jobs, "the empty page after an exactly full one unlists the job past it")
	last, _ := r.Last(1, "job-100")
	require.NotNil(t, last, "--why keeps the unlisted job's last decision")

	store.remove("job-050")
	sweep()
	require.Equal(t, 99, r.Health().Jobs, "a short final page unlists a job missing inside it")
}
