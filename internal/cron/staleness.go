package cron

import "time"

// RunStaleness is advisory evidence age, derived on reads and never persisted.
type RunStaleness struct {
	Stale   bool      `json:"stale"`
	StaleAt time.Time `json:"stale_at"`
	Basis   string    `json:"basis" enum:"timeout_seconds,default"`
}

// Staleness evaluates running evidence using the current job timeout plus a
// 15-minute reporting margin, or 24 hours when no positive timeout is set.
// Deadlines after the last UTC RFC3339 instant are clamped to it.
func Staleness(status string, updatedAt time.Time, timeoutSeconds int64, now time.Time) *RunStaleness {
	if status != "running" {
		return nil
	}
	deadline, basis := updatedAt.Add(24*time.Hour), "default"
	if timeoutSeconds > 0 {
		// The maximum accepted timeout and margin overflow a single Duration.
		deadline, basis = updatedAt.Add(time.Duration(timeoutSeconds)*time.Second).Add(15*time.Minute), "timeout_seconds"
	}
	if last := time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC); deadline.After(last) {
		deadline = last
	}
	return &RunStaleness{Stale: !now.Before(deadline), StaleAt: deadline, Basis: basis}
}
