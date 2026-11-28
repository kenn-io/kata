package db

import (
	"context"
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
func (a CronSQL) ExplainRecurring(ctx context.Context, projectID int64, jobUID string, now time.Time) (out RecurringExplanation, err error) {
	defer func() {
		if err != nil && out.Reason == "" {
			out.Reason = cron.DispatchError
		}
		out.Detail = out.Reason.PublicDetail()
	}()
	tx, err := a.BeginRead(ctx)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()
	in := DispatchRecurringCronIn{ProjectID: projectID, JobUID: jobUID, Now: now}
	g, err := a.recurringGateTx(ctx, tx, in, false)
	out.Reason = g.reason
	if err != nil || g.reason != "" {
		return out, err
	}
	progress, err := readRecurringProgress(g.parent, g.job.UID)
	if err != nil {
		out.Reason = cron.DispatchProgressInvalid
		return out, err
	}
	batch, err := cron.PlanRecurring(g.job.Definition, g.job.DefinitionEventUID, progress, in.Now)
	if err != nil {
		out.Reason = cron.DispatchScheduleInvalid
		return out, err
	}
	if _, err = recurringRecipient(g.job, g.parent); err != nil {
		out.Reason = cron.DispatchRecipientInvalid
		return out, err
	}
	out.Reason = recurringBatchReason(batch, cron.DispatchDue)
	return out, nil
}

func recurringBatchReason(batch cron.RecurringBatch, delivered cron.DispatchReason) cron.DispatchReason {
	switch {
	case len(batch.Due) > 0:
		return delivered
	case batch.Progress.Scan != nil:
		return cron.DispatchScanning
	case batch.Skipped.Count > 0:
		return cron.DispatchSkipped
	default:
		return cron.DispatchIdle
	}
}
