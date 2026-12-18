package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/db"
)

const defaultDueNotificationSweepInterval = 30 * time.Second

// maxRecurringBatchesPerSweep bounds one job's work per sweep so a huge
// backlog cannot starve other jobs; the next sweep continues from progress.
const maxRecurringBatchesPerSweep = 20

// recurringSweepPageSize is how many recurring jobs one sweep lists; tests
// shrink it to cross page boundaries with a few jobs.
var recurringSweepPageSize = 100

// DueNotificationSweeper surfaces reached planning dates and native recurring
// child issues through the same notify.* inbox slots written by kata notify,
// and records each newly reached scheduled_on value as issue.scheduled_reached.
type DueNotificationSweeper struct {
	CronRecorder    *CronDispatchRecorder
	DB              db.Storage
	Publish         EventPublisher
	DefaultTimezone string
	// LiveDefaultTimezone, when set, replaces DefaultTimezone on each pass.
	LiveDefaultTimezone func() string
	Interval            time.Duration
	OnError             func(error)
	IdleAdmission       activity.WaitableAdmission
	recurringAfterUID   string
	// reachedFloor caches the database's stored reached-schedule floor.
	reachedFloor *time.Time
}

// NewDueNotificationSweeper constructs a sweeper for the provided store and event publisher.
func NewDueNotificationSweeper(store db.Storage, publisher EventPublisher, defaultTimezone string) *DueNotificationSweeper {
	return &DueNotificationSweeper{DB: store, Publish: publisher, DefaultTimezone: defaultTimezone}
}

func (s *DueNotificationSweeper) defaultTimezone() string {
	if s.LiveDefaultTimezone != nil {
		return s.LiveDefaultTimezone()
	}
	return s.DefaultTimezone
}

// RunOnce reconciles every current candidate once. One malformed issue is
// reported without preventing other due issues from reaching their inboxes.
func (s *DueNotificationSweeper) RunOnce(ctx context.Context, now time.Time) error {
	_, _, err := s.runOnce(ctx, now)
	return err
}

func (s *DueNotificationSweeper) runOnce(ctx context.Context, now time.Time) (<-chan struct{}, bool, error) {
	var idleLease *activity.Lease
	if s.IdleAdmission != nil {
		var admitted bool
		var retry <-chan struct{}
		idleLease, admitted, retry = s.IdleAdmission()
		if !admitted {
			return retry, true, nil
		}
		defer idleLease.Release()
	}
	var fork activity.Admission
	if idleLease != nil {
		fork = idleLease.Fork
	}
	var errs []error
	requestProjects, err := s.DB.ListCronRequestProjects(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	for _, projectID := range requestProjects {
		event, err := s.DB.SweepCronRequests(ctx, projectID, now)
		// A malformed retained value may accompany successful expiry. Publish the
		// committed event before reporting that error or attempting another project.
		if event != nil {
			s.Publish.EventFrom(event.ProjectID, *event, fork)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("expire cron requests in project %d: %w", projectID, err))
		}
	}

	if s.reachedFloor == nil {
		// Without a floor the sweep still delivers inbox requests but records
		// no reached schedule, so a failed read cannot replay overdue dates.
		if floor, err := s.DB.EnsureScheduledReachedFloor(ctx, now); err != nil {
			errs = append(errs, err)
		} else {
			s.reachedFloor = &floor
		}
	}
	ids, err := s.DB.ListDueNotificationIssueIDs(ctx, now)
	if err != nil {
		errs = append(errs, err)
	}
	for _, issueID := range ids {
		result, err := s.DB.ReconcileDueNotification(ctx, db.ReconcileDueNotificationIn{
			IssueID: issueID, Now: now, DefaultTimezone: s.defaultTimezone(), ScheduledReachedFloor: s.reachedFloor,
		})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, event := range []*db.Event{result.Reached, result.Event} {
			if event != nil {
				s.Publish.EventFrom(event.ProjectID, *event, fork)
			}
		}
		if result.NotificationErr != nil {
			errs = append(errs, fmt.Errorf("plan inbox request for issue %d: %w", issueID, result.NotificationErr))
		}
	}
	candidates, err := s.DB.ListRecurringCronJobs(ctx, s.recurringAfterUID, recurringSweepPageSize)
	if err != nil {
		errs = append(errs, err)
		s.recurringAfterUID = ""
	} else {
		if s.CronRecorder != nil {
			s.CronRecorder.Unlist(s.recurringAfterUID, candidates, len(candidates) < recurringSweepPageSize)
		}
		for _, candidate := range candidates {
			s.recurringAfterUID = candidate.JobUID
			if err := s.dispatchRecurring(ctx, candidate, now, fork); err != nil {
				errs = append(errs, err)
			}
		}
		if len(candidates) < recurringSweepPageSize {
			s.recurringAfterUID = ""
		}
	}
	return nil, false, errors.Join(errs...)
}

// dispatchRecurring drains a job's backlog in bounded batches so a long
// pause catches up within one sweep instead of one batch per interval.
func (s *DueNotificationSweeper) dispatchRecurring(ctx context.Context, candidate db.RecurringCronCandidate, now time.Time, fork activity.Admission) error {
	in := db.DispatchRecurringCronIn{ProjectID: candidate.ProjectID, JobUID: candidate.JobUID, ExpectedEventUID: candidate.ExpectedEventUID, Now: now}
	for range maxRecurringBatchesPerSweep {
		out, err := s.DB.DispatchRecurringCron(ctx, in)
		for _, event := range out.Events {
			s.Publish.EventFrom(event.ProjectID, event, fork)
		}
		if s.CronRecorder != nil {
			s.CronRecorder.Record(ctx, candidate, out, err, now)
		}
		if err != nil {
			return fmt.Errorf("dispatch recurring job %s in project %d: %w", candidate.JobUID, candidate.ProjectID, err)
		}
		if !out.More {
			return nil
		}
	}
	return nil
}

// Run performs one startup pass, then reconciles every interval until the
// daemon context is canceled.
func (s *DueNotificationSweeper) Run(ctx context.Context) error {
	interval := s.Interval
	if interval <= 0 {
		interval = defaultDueNotificationSweepInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		retry, denied, err := s.runOnce(ctx, time.Now().UTC())
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return err
			}
			if s.OnError != nil {
				s.OnError(err)
			}
		}
		if denied && retry != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-retry:
				continue
			}
		}
		if denied {
			<-ctx.Done()
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
