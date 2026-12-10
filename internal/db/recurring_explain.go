package db

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/cron"
)

// RecurringExplanation describes live eligibility, never a committed delivery.
// Detail is always a public fixed message.
type RecurringExplanation struct {
	Reason cron.DispatchReason `json:"reason"`
	Detail string              `json:"detail,omitempty"`
}

// ExplainRecurring must run in a backend's consistent read-only transaction.
// It shares the dispatch gates but omits write locks and mutation authority.
func (a CronSQL) ExplainRecurring(ctx context.Context, projectID int64, jobUID string, now time.Time) (RecurringExplanation, error) {
	var out RecurringExplanation
	var failureReason cron.DispatchReason
	err := a.ReadTransact(ctx, func(tx *sql.Tx) (txErr error) {
		out = RecurringExplanation{}
		failureReason = ""
		defer func() {
			if txErr != nil {
				failureReason = out.Reason
			}
		}()
		in := DispatchRecurringCronIn{ProjectID: projectID, JobUID: jobUID, Now: now}
		g, err := a.recurringGateTx(ctx, tx, in, false)
		out.Reason = g.reason
		if err != nil || g.reason != "" {
			return err
		}
		_, progress, reason, err := recurringPlanProgress(g)
		if err != nil {
			out.Reason = reason
			return err
		}
		batch, err := cron.PlanRecurring(g.job.Definition, g.job.DefinitionEventUID, progress, in.Now)
		if err != nil {
			out.Reason = cron.DispatchScheduleInvalid
			return err
		}
		if _, err = recurringRecipient(g.job, g.parent); err != nil {
			out.Reason = cron.DispatchRecipientInvalid
			return err
		}
		out.Reason = recurringBatchReason(progress, batch, cron.DispatchDue)
		return nil
	})
	if err != nil {
		if failureReason == "" {
			failureReason = cron.DispatchError
		}
		return RecurringExplanation{Reason: failureReason, Detail: failureReason.PublicDetail()}, err
	}
	out.Detail = out.Reason.PublicDetail()
	return out, nil
}

// recurringPlanProgress returns stored progress and the progress planning
// starts from after the applicable delivery cutoff.
func recurringPlanProgress(g recurringGate) (stored, planned cron.RecurringProgress, reason cron.DispatchReason, err error) {
	stored, err = readRecurringProgress(g.parent, g.job.UID)
	if err != nil {
		return stored, stored, cron.DispatchProgressInvalid, err
	}
	passover := CronPassoverFromMetadata(g.project.Metadata, g.job.UID)
	if passover == nil {
		return stored, stored, "", nil
	}
	if passover.Invalid {
		return stored, stored, cron.DispatchPassoverInvalid, fmt.Errorf("%w: invalid applicable cron passover", cron.ErrInvalid)
	}
	planned, err = cron.ApplyPassover(stored, passover.Through)
	if err != nil {
		return stored, stored, cron.DispatchPassoverInvalid, err
	}
	return stored, planned, "", nil
}

func recurringBatchReason(previous cron.RecurringProgress, batch cron.RecurringBatch, delivered cron.DispatchReason) cron.DispatchReason {
	switch {
	case len(batch.Due) > 0:
		return delivered
	case batch.Progress.Scan != nil:
		return cron.DispatchScanning
	case batch.Progress.Through.After(previous.Through):
		return cron.DispatchSkipped
	default:
		return cron.DispatchIdle
	}
}
