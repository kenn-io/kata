package db

import (
	"context"
	"strings"
)

// CronJobControlRead keeps a job and its effective project metadata cutoff in
// the same backend snapshot without changing the portable definition record.
type CronJobControlRead struct {
	Job      CronJob
	Passover *CronPassoverState
	// LastRun is the job's latest run by creation time, then UID; nil when
	// the job never ran.
	LastRun *CronRunView
}

// JobControlRead returns one consistent definition and effective cutoff.
func (a CronSQL) JobControlRead(ctx context.Context, projectID int64, id string) (CronJobControlRead, error) {
	values, err := a.jobControlReads(ctx, projectID, strings.ToUpper(id), true)
	if err != nil {
		return CronJobControlRead{}, err
	}
	if len(values) == 0 {
		return CronJobControlRead{}, ErrNotFound
	}
	return values[0], nil
}

// JobControlReads returns consistent definition and cutoff pairs.
func (a CronSQL) JobControlReads(ctx context.Context, projectID int64, includeDeleted bool) ([]CronJobControlRead, error) {
	return a.jobControlReads(ctx, projectID, "", includeDeleted)
}
func (a CronSQL) jobControlReads(ctx context.Context, projectID int64, id string, includeDeleted bool) ([]CronJobControlRead, error) {
	// One joined statement supplies both records under one database snapshot,
	// including PostgreSQL's default statement isolation and SQLite WAL reads.
	query := "SELECT j." + strings.ReplaceAll(cronDefinitionColumns, ",", ",j.") + ",p.metadata,e.actor FROM cron_jobs j JOIN projects p ON p.id=j.project_id LEFT JOIN events e ON e.uid=j.definition_event_uid AND e.project_id=j.project_id WHERE j.project_id=$1 AND p.deleted_at IS NULL"
	args := []any{projectID}
	if id != "" {
		query += " AND j.uid=$2"
		args = append(args, id)
	}
	if !includeDeleted {
		query += " AND j.deleted_at IS NULL"
	}
	query += " ORDER BY j.name,j.uid"
	rows, err := a.Query.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	values := []CronJobControlRead{}
	for rows.Next() {
		var metadata JSONBlob
		row, err := scanCronRead(rows, &metadata)
		if err != nil {
			return nil, err
		}
		job, err := jobFromRow(row)
		if err != nil {
			return nil, err
		}
		values = append(values, CronJobControlRead{Job: job, Passover: CronPassoverFromMetadata(metadata, job.UID)})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return values, a.attachJobControlLastRuns(ctx, projectID, id, includeDeleted, values)
}

// attachJobControlLastRuns sets each read job's latest run by creation time,
// then UID. The correlated subquery seeks idx_cron_runs_job_time once per job,
// so a busy job's older history is never loaded. A run is evidence beside the
// job, not part of its definition snapshot, so it is read by its own statement.
func (a CronSQL) attachJobControlLastRuns(ctx context.Context, projectID int64, id string, includeDeleted bool, values []CronJobControlRead) error {
	if len(values) == 0 {
		return nil
	}
	jobWhere := "j.project_id=$1"
	args := []any{projectID}
	if id != "" {
		jobWhere += " AND j.uid=$2"
		args = append(args, id)
	}
	if !includeDeleted {
		jobWhere += " AND j.deleted_at IS NULL"
	}
	lastRuns, err := a.lastRunsByJob(ctx, "project_id=$1 AND ", jobWhere, args)
	if err != nil {
		return err
	}
	for i := range values {
		if run, ok := lastRuns[values[i].Job.UID]; ok {
			values[i].LastRun = &run
		}
	}
	return nil
}

// lastRunsByJob returns each matching job's latest run by creation time, then
// UID, keyed by job UID.
func (a CronSQL) lastRunsByJob(ctx context.Context, outerPrefix, jobWhere string, args []any) (map[string]CronRunView, error) {
	query := "SELECT " + cronRunReadColumns + " FROM cron_runs WHERE " + outerPrefix + `uid IN (
		SELECT (SELECT r.uid FROM cron_runs r WHERE r.project_id=j.project_id AND r.job_uid=j.uid ORDER BY r.created_at DESC,r.uid DESC LIMIT 1)
		FROM cron_jobs j WHERE ` + jobWhere + ")"
	rows, err := a.Query.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	byJob := map[string]CronRunView{}
	for rows.Next() {
		run, err := scanCronRunNamedRow(rows)
		if err != nil {
			return nil, err
		}
		if run.JobUID == nil {
			continue
		}
		byJob[*run.JobUID] = run
	}
	return byJob, rows.Err()
}
