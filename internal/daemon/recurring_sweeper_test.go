package daemon_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// An undecodable document must not prevent delivery or starve later pages.
func TestSweepLifecycle(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	p, e := env.DB.CreateProject(ctx, "recurring-project")
	require.NoError(t, e)
	parent, _, e := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "Continuing commitment", Author: "operator"})
	require.NoError(t, e)
	var jobs []db.CronJob
	for i := range 102 {
		j := cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 7200}, Action: cron.Action{Kind: "notify", Recipient: "current-owner-or-author"}, Issue: &cron.IssuePolicy{Kind: "per-run", ParentUID: parent.UID, Title: "Review"}, Overlap: "allow", Catchup: "latest"}
		job, _, e := env.DB.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, Name: fmt.Sprintf("Review %03d", i), Actor: "operator", Definition: j})
		require.NoError(t, e)
		jobs = append(jobs, job)
	}
	// The JSON document remains syntactically valid but strict stored decoding fails.
	bad := jobs[0]
	raw, e := json.Marshal(bad.Definition)
	require.NoError(t, e)
	var body map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(raw, &body))
	body["unknown_future_field"] = []byte(`true`)
	raw, e = json.Marshal(body)
	require.NoError(t, e)
	q := env.DB
	_, e = q.ExecContext(ctx, `UPDATE cron_jobs SET definition_json=$1 WHERE uid=$2`, string(raw), bad.UID)
	require.NoError(t, e)
	publisher := daemon.NewEventBroadcaster()
	sub := publisher.Subscribe(daemon.SubFilter{ProjectID: p.ID})
	defer sub.Unsub()
	sink := &captureHookSink{}
	s := daemon.NewDueNotificationSweeper(env.DB, daemon.NewEventPublisher(publisher, sink), "UTC")
	now := time.Now().UTC().Add(3 * time.Hour)
	require.ErrorContains(t, s.RunOnce(ctx, now), bad.UID, "operators can find the failing job")
	children, e := env.DB.ListIssues(ctx, db.ListIssuesParams{ProjectID: p.ID})
	require.NoError(t, e)
	require.Len(t, children, 100, "one malformed and 99 healthy candidates on first page")
	require.Len(t, sink.events, 198)
	for _, event := range sink.events {
		if event.Type == "issue.created" {
			require.NotNil(t, event.IssueUID)
			_, e = env.DB.IssueByUID(ctx, *event.IssueUID, db.IncludeDeletedNo)
			require.NoError(t, e, "publication observes committed child")
		}
	}
	require.NoError(t, s.RunOnce(ctx, now))
	children, e = env.DB.ListIssues(ctx, db.ListIssuesParams{ProjectID: p.ID})
	require.NoError(t, e)
	require.Len(t, children, 102, "remaining jobs are delivered on the next tick")
	s.IdleAdmission = func() (*activity.Lease, bool, <-chan struct{}) { return nil, false, nil }
	require.NoError(t, s.RunOnce(ctx, now.Add(3*time.Hour)))
	require.Len(t, sink.events, 202, "withdrawn admission writes and publishes nothing")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	s.IdleAdmission = nil
	require.ErrorIs(t, s.RunOnce(canceled, now), context.Canceled)
}

type recurringListFailure struct{ db.Storage }

func (s recurringListFailure) ListRecurringCronJobs(context.Context, string, int) ([]db.RecurringCronCandidate, error) {
	return nil, errors.New("injected native listing failure")
}

func TestSweepNativeListingFailureKeepsDateNotifications(t *testing.T) {
	env := testenv.New(t)
	p, e := env.DB.CreateProject(t.Context(), "planning-project")
	require.NoError(t, e)
	_, _, e = env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: p.ID, Title: "Due work", Author: "operator", Metadata: map[string]jsontext.Value{"scheduled_on": []byte(`"2026-01-01"`)}})
	require.NoError(t, e)
	sink := &captureHookSink{}
	s := daemon.NewDueNotificationSweeper(recurringListFailure{env.DB}, daemon.NewEventPublisher(daemon.NewEventBroadcaster(), sink), "UTC")
	require.ErrorContains(t, s.RunOnce(t.Context(), time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)), "injected native listing failure")
	require.Len(t, sink.events, 2)
	require.Equal(t, "issue.scheduled_reached", sink.events[0].Type)
	require.Equal(t, "issue.metadata_updated", sink.events[1].Type)
}

// One sweep drains an all-catch-up backlog larger than a single dispatch batch.
func TestSweepDrainsRecurringBacklog(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	p, e := env.DB.CreateProject(ctx, "recurring-project")
	require.NoError(t, e)
	parent, _, e := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "Continuing commitment", Author: "operator"})
	require.NoError(t, e)
	j := cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 7200}, Action: cron.Action{Kind: "notify", Recipient: "current-owner-or-author"}, Issue: &cron.IssuePolicy{Kind: "per-run", ParentUID: parent.UID, Title: "Review"}, Overlap: "allow", Catchup: "all"}
	_, _, e = env.DB.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, Name: "Review", Actor: "operator", Definition: j})
	require.NoError(t, e)
	s := daemon.NewDueNotificationSweeper(env.DB, daemon.NewEventPublisher(daemon.NewEventBroadcaster(), &captureHookSink{}), "UTC")
	require.NoError(t, s.RunOnce(ctx, time.Now().UTC().Add(10*24*time.Hour+time.Minute)))
	children, e := env.DB.ChildrenOfIssue(ctx, parent.ID)
	require.NoError(t, e)
	require.Equal(t, 120, len(children), "ten days of two-hour occurrences arrive in one sweep")
}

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
		recorder := daemon.NewCronDispatchRecorder(filepath.Join(t.TempDir(), "dispatch.jsonl"))
		t.Cleanup(func() { require.NoError(t, recorder.Close()) })
		sweeper := daemon.NewDueNotificationSweeper(store, daemon.EventPublisher{}, "UTC")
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

type retryPageStore struct {
	repeatingFailureStore
	cursors []string
}

func (s *retryPageStore) ListRecurringCronJobs(_ context.Context, after string, _ int) ([]db.RecurringCronCandidate, error) {
	s.cursors = append(s.cursors, after)
	if len(s.cursors) == 2 {
		return nil, errors.New("injected listing failure")
	}
	if after == "" {
		candidates := make([]db.RecurringCronCandidate, 100)
		for i := range candidates {
			candidates[i].ProjectID = 1
			candidates[i].JobUID = fmt.Sprintf("job-%03d", i)
		}
		return candidates, nil
	}
	return []db.RecurringCronCandidate{{ProjectID: 1, JobUID: "job-100"}}, nil
}

func (s *retryPageStore) DispatchRecurringCron(context.Context, db.DispatchRecurringCronIn) (db.DispatchRecurringCronOut, error) {
	return db.DispatchRecurringCronOut{Reason: cron.DispatchIdle}, nil
}

func TestRecurringSweeperRestartsAfterFailedPage(t *testing.T) {
	store := &retryPageStore{}
	s := daemon.NewDueNotificationSweeper(store, daemon.EventPublisher{}, "UTC")
	recorder := daemon.NewCronDispatchRecorder(filepath.Join(t.TempDir(), "dispatch.jsonl"))
	t.Cleanup(func() { require.NoError(t, recorder.Close()) })
	s.CronRecorder = recorder
	require.NoError(t, s.RunOnce(t.Context(), time.Now()))
	first, _ := recorder.Last(1, "job-000")
	require.NotNil(t, first)
	require.Error(t, s.RunOnce(t.Context(), time.Now()))
	require.NoError(t, s.RunOnce(t.Context(), time.Now()))
	// A restarted first page needs another sweep to complete enumeration.
	if store.cursors[2] == "" {
		require.NoError(t, s.RunOnce(t.Context(), time.Now()))
	}
	if store.cursors[2] != "" {
		t.Errorf("request after failure used cursor %q; want empty cursor", store.cursors[2])
	}
	first, _ = recorder.Last(1, "job-000")
	if first == nil {
		t.Error("first-page observation was pruned after the complete pass")
	}
}
