package daemon

import (
	"context"
	"errors"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

func cronRunsWithStaleness(ctx context.Context, cfg ServerConfig, runs []db.CronRunView) ([]api.CronRun, error) {
	type jobKey struct {
		projectID int64
		uid       string
	}
	timeouts := map[jobKey]int64{}
	for _, run := range runs {
		if run.Status != "running" || run.JobUID == nil {
			continue
		}
		key := jobKey{run.ProjectID, *run.JobUID}
		if _, ok := timeouts[key]; ok {
			continue
		}
		job, err := cfg.DB.CronJob(ctx, run.ProjectID, *run.JobUID)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return nil, err
		}
		timeouts[key] = job.Definition.TimeoutSeconds
	}
	now := daemonObservationTime(cfg)
	out := make([]api.CronRun, 0, len(runs))
	for _, run := range runs {
		var timeout int64
		if run.JobUID != nil {
			timeout = timeouts[jobKey{run.ProjectID, *run.JobUID}]
		}
		value := api.CronRunFrom(run)
		value.Staleness = cron.Staleness(run.Status, run.UpdatedAt, timeout, now)
		out = append(out, value)
	}
	return out, nil
}
