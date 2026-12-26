package db

import (
	"strings"
	"time"

	"go.kenn.io/kata/internal/cron"
)

// RecurringCronCandidate avoids decoding a page's documents before individual dispatch.
type RecurringCronCandidate struct {
	ProjectID        int64
	JobUID           string
	ExpectedEventUID string
}

// DispatchRecurringCronIn fences dispatch to the enumerated definition and clock.
type DispatchRecurringCronIn struct {
	ProjectID        int64
	JobUID           string
	ExpectedEventUID string
	Now              time.Time
}

// DispatchRecurringCronOut contains only events from the committed transaction.
type DispatchRecurringCronOut struct {
	Events    []Event
	More      bool
	Reason    cron.DispatchReason
	Delivered int
}

// RecurringWriteKey is the context key that marks a write by a recurring job.
type RecurringWriteKey struct{}

// RecurringMetadataKey reports whether only recurring jobs write this key.
func RecurringMetadataKey(key string) bool {
	return key == "cron.occurrence" || strings.HasPrefix(key, "cron.progress.")
}
