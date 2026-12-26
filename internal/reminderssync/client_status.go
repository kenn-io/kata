package reminderssync

import (
	"context"
	"time"

	"go.kenn.io/kata/internal/issuesync"
)

func statusObservation(reminder Reminder, at time.Time) (issuesync.StatusObservation, error) {
	if err := ValidateID(reminder.ID); err != nil || reminder.ListID == "" {
		return issuesync.StatusObservation{}, blocked("Reminders reminder is unavailable")
	}
	raw := reminderStatusRaw(reminder)
	at = at.UTC().Truncate(time.Millisecond)
	if reminder.UpdatedAt != nil {
		at = reminder.UpdatedAt.UTC().Truncate(time.Millisecond)
	}
	obs := issuesync.StatusObservation{RawStatus: &raw, Status: "open", Version: at}
	if reminder.Completed {
		obs.Status = "closed"
		obs.ClosedReason = "done"
		obs.ClosedAt = new(at)
	}
	return obs, nil
}

func statusReadError(err error) error {
	if _, ok := err.(*issuesync.StatusError); ok {
		return err
	}
	if err == context.Canceled || err == context.DeadlineExceeded {
		return err
	}
	return blocked("Reminders status source is unavailable")
}
