package daemon

import (
	"context"
	"errors"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

func cronNow(cfg ServerConfig) time.Time {
	if cfg.CronClock != nil {
		return cfg.CronClock()
	}
	return time.Now()
}

func cronRunWithStaleness(ctx context.Context, cfg ServerConfig, run db.CronRunView) (api.CronRun, error) {
	out := api.CronRunFrom(run)
	if run.Status != "running" {
		return out, nil
	}
	timeout, err := cronJobTimeout(ctx, cfg, run.ProjectID, run.JobUID)
	if err != nil {
		return out, err
	}
	out.Staleness = cron.Staleness(run.Status, run.UpdatedAt, timeout, cronNow(cfg))
	return out, nil
}

func cronJobTimeout(ctx context.Context, cfg ServerConfig, projectID int64, jobUID *string) (int64, error) {
	if jobUID == nil {
		return 0, nil
	}
	job, err := cfg.DB.CronJob(ctx, projectID, *jobUID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return 0, err
	}
	return job.Definition.TimeoutSeconds, nil
}

func cronRunsWithStaleness(ctx context.Context, cfg ServerConfig, projectID int64, runs []db.CronRunView) ([]api.CronRun, error) {
	timeouts := map[string]int64{}
	for _, run := range runs {
		if run.Status != "running" || run.JobUID == nil {
			continue
		}
		if _, ok := timeouts[*run.JobUID]; ok {
			continue
		}
		timeout, err := cronJobTimeout(ctx, cfg, projectID, run.JobUID)
		if err != nil {
			return nil, err
		}
		timeouts[*run.JobUID] = timeout
	}
	now := cronNow(cfg)
	out := make([]api.CronRun, 0, len(runs))
	for _, run := range runs {
		var timeout int64
		if run.JobUID != nil {
			timeout = timeouts[*run.JobUID]
		}
		value := api.CronRunFrom(run)
		value.Staleness = cron.Staleness(run.Status, run.UpdatedAt, timeout, now)
		out = append(out, value)
	}
	return out, nil
}
