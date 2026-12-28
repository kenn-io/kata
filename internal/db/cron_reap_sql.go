package db

import (
	"errors"
	"time"
)

// ReapCronRun records an operator's unknown outcome without changing run identity.
type ReapCronRun struct {
	ProjectID, ExpectedRevision int64
	UID, Actor                  string
	Force                       bool
	Now                         time.Time
	Access                      CronAccessCheck
}

var (
	// ErrCronRunNotRunning means the run is no longer running and cannot be reaped.
	ErrCronRunNotRunning = errors.New("cron run is not running")
	// ErrCronRunNotStale means the run has not reached its stale deadline and cannot be reaped.
	ErrCronRunNotStale = errors.New("cron run is not stale")
	// ErrCronRunUnevaluated means staleness cannot be evaluated because the job definition cannot be decoded.
	ErrCronRunUnevaluated = errors.New("cron run staleness cannot be evaluated")
)

// CronRunNotStaleError retains the evaluated deadline for an operator conflict.
type CronRunNotStaleError struct{ StaleAt time.Time }

func (e *CronRunNotStaleError) Error() string { return ErrCronRunNotStale.Error() }
func (e *CronRunNotStaleError) Unwrap() error { return ErrCronRunNotStale }
