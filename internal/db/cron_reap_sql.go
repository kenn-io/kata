package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/kata/internal/cron"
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

// ReapRun atomically checks current evidence and policy, then emits an ordinary
// observation attributed to the operator while keeping the starter's identity.
func (a CronSQL) ReapRun(ctx context.Context, in ReapCronRun) (CronRunObservationResult, error) {
	recordedAt := in.Now.UTC().Truncate(time.Millisecond)
	// PostgreSQL JSONB cannot store U+0000. Keep new operator input portable
	// across backends without changing the existing observation format.
	if strings.ContainsRune(in.Actor, 0) {
		return CronRunObservationResult{}, fmt.Errorf("%w: operator actor cannot contain U+0000", cron.ErrInvalid)
	}
	if len(in.Actor) > 256 || !utf8.ValidString(in.Actor) || recordedAt.IsZero() || recordedAt.Year() < 0 || recordedAt.Year() > 9999 {
		return CronRunObservationResult{}, fmt.Errorf("%w: invalid reap request", cron.ErrInvalid)
	}
	var out CronRunObservationResult
	err := a.transactProject(ctx, in.ProjectID, func(tx *sql.Tx) error {
		project, err := a.openCronProject(ctx, tx, in.ProjectID)
		if err != nil {
			return err
		}
		if err := a.checkCronGrant(ctx, tx, project.UID, in.Access, "observe"); err != nil {
			return err
		}
		actor, err := a.effectiveMutationActor(ctx, tx, in.ProjectID, in.Actor)
		if err != nil {
			return err
		}
		view, err := (CronSQL{Query: tx}).Run(ctx, in.ProjectID, in.UID)
		if err != nil {
			return err
		}
		value := view.CronRun
		if value.Revision != in.ExpectedRevision {
			return ErrCronConflict
		}
		if value.Status != "running" {
			return ErrCronRunNotRunning
		}
		if !in.Force {
			var timeout int64
			if value.JobUID != nil {
				job, err := (CronSQL{Query: tx}).Job(ctx, in.ProjectID, *value.JobUID)
				switch {
				case err == nil:
					timeout = job.Definition.TimeoutSeconds
				case errors.Is(err, ErrNotFound):
				case errors.Is(err, cron.ErrInvalid):
					return ErrCronRunUnevaluated
				default:
					return err
				}
			}
			verdict := cron.Staleness(value.Status, value.UpdatedAt, timeout, in.Now)
			if !verdict.Stale {
				return &CronRunNotStaleError{StaleAt: verdict.StaleAt}
			}
		}
		value.Status, value.UpdatedAt, value.Revision = "unknown", recordedAt, value.Revision+1
		if err := validateCronRun(value); err != nil {
			return err
		}
		if err := checkCronRunFeatureAdmission(ctx, tx, in.ProjectID, value.Summary.HasSessions(), value.Summary.UsesV2()); err != nil {
			return err
		}
		event, err := a.insertCronRunEvent(ctx, tx, project, value, actor)
		if err != nil {
			return err
		}
		if err := writeCronRunRow(ctx, tx, value, false, in.ExpectedRevision, recordedAt); err != nil {
			return err
		}
		view, err = a.runView(ctx, tx, value.UID)
		if err != nil {
			return err
		}
		out = CronRunObservationResult{Run: view, Events: []Event{event}}
		return nil
	})
	if err != nil {
		return CronRunObservationResult{}, err
	}
	return out, nil
}
