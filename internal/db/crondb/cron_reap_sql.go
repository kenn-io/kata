package crondb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

// ReapRun atomically checks current evidence and policy, then emits an ordinary
// observation attributed to the operator while keeping the starter's identity.
func (a CronSQL) ReapRun(ctx context.Context, in db.ReapCronRun) (db.CronRunObservationResult, error) {
	recordedAt := in.Now.UTC().Truncate(time.Millisecond)
	// PostgreSQL JSONB cannot store U+0000. Keep new operator input portable
	// across backends without changing the existing observation format.
	if strings.ContainsRune(in.Actor, 0) {
		return db.CronRunObservationResult{}, fmt.Errorf("%w: operator actor cannot contain U+0000", cron.ErrInvalid)
	}
	if len(in.Actor) > 256 || !utf8.ValidString(in.Actor) || recordedAt.IsZero() || recordedAt.Year() < 0 || recordedAt.Year() > 9999 {
		return db.CronRunObservationResult{}, fmt.Errorf("%w: invalid reap request", cron.ErrInvalid)
	}
	var out db.CronRunObservationResult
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
			return db.ErrCronConflict
		}
		if value.Status != "running" {
			return db.ErrCronRunNotRunning
		}
		if !in.Force {
			var timeout int64
			if value.JobUID != nil {
				job, err := (CronSQL{Query: tx}).Job(ctx, in.ProjectID, *value.JobUID)
				switch {
				case err == nil:
					timeout = job.Definition.TimeoutSeconds
				case errors.Is(err, db.ErrNotFound):
				case errors.Is(err, cron.ErrInvalid):
					return db.ErrCronRunUnevaluated
				default:
					return err
				}
			}
			verdict := cron.Staleness(value.Status, value.UpdatedAt, timeout, in.Now)
			if !verdict.Stale {
				return &db.CronRunNotStaleError{StaleAt: verdict.StaleAt}
			}
		}
		value.Status, value.UpdatedAt, value.Revision = "unknown", recordedAt, value.Revision+1
		if err := db.ValidateCronRun(value); err != nil {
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
		out = db.CronRunObservationResult{Run: view, Events: []db.Event{event}}
		return nil
	})
	if err != nil {
		return db.CronRunObservationResult{}, err
	}
	return out, nil
}
