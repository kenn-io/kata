package cronapi

import (
	"context"
	"errors"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

func cronRunsWithStaleness(ctx context.Context, cfg httpd.Config, runs []db.CronRunView) ([]api.CronRun, error) {
	type jobKey struct {
		projectID int64
		uid       string
	}
	type jobPolicy struct {
		timeout   int64
		evaluated bool
	}
	policies := map[jobKey]jobPolicy{}
	for _, run := range runs {
		if run.Status != "running" || run.JobUID == nil {
			continue
		}
		key := jobKey{run.ProjectID, *run.JobUID}
		if _, ok := policies[key]; ok {
			continue
		}
		job, err := cfg.DB.CronJob(ctx, run.ProjectID, *run.JobUID)
		switch {
		case err == nil:
			policies[key] = jobPolicy{timeout: job.Definition.TimeoutSeconds, evaluated: true}
		case errors.Is(err, db.ErrNotFound):
			policies[key] = jobPolicy{evaluated: true}
		case errors.Is(err, cron.ErrInvalid):
			// Leave staleness unevaluated when a stored job cannot be decoded by this release.
			policies[key] = jobPolicy{evaluated: false}
		default:
			return nil, err
		}
	}
	now := httpd.DaemonObservationTime(cfg)
	out := make([]api.CronRun, 0, len(runs))
	for _, run := range runs {
		value := api.CronRunFrom(run)
		if run.Status == "running" {
			if run.JobUID == nil {
				value.Staleness = cron.Staleness(run.Status, run.UpdatedAt, 0, now)
			} else if policy := policies[jobKey{run.ProjectID, *run.JobUID}]; policy.evaluated {
				value.Staleness = cron.Staleness(run.Status, run.UpdatedAt, policy.timeout, now)
			}
		}
		out = append(out, value)
	}
	return out, nil
}
