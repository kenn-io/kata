package crondb

import (
	"context"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/db"
)

// cronProjectPredicate is shared by fleet jobs, runs and cursor lookups. The
// authorized boundary is applied before ordering, limiting or cursor hydration.
func cronProjectPredicate(ctx context.Context, ids []int64, args *[]any) string {
	bind := func(value any) string { *args = append(*args, value); return fmt.Sprintf("$%d", len(*args)) }
	query := "project_id IN (SELECT id FROM projects WHERE deleted_at IS NULL AND name<>" + bind(db.SystemProjectName) + " AND " + db.AuthorizedProjectPredicate(ctx, "uid", bind)
	if ids != nil {
		if len(ids) == 0 {
			query += " AND 1=0"
		} else {
			places := make([]string, len(ids))
			for n, id := range ids {
				places[n] = bind(id)
			}
			query += " AND id IN (" + strings.Join(places, ",") + ")"
		}
	}
	return query + ")"
}

// AllJobs lists definitions and their latest runs across active, authorized
// projects in stable order.
func (a CronSQL) AllJobs(ctx context.Context, in db.CronAllList) ([]db.CronFleetJob, error) {
	rows, err := a.listJobs(ctx, in)
	if err != nil {
		return nil, err
	}
	result := make([]db.CronFleetJob, 0, len(rows))
	for _, row := range rows {
		job, err := jobFromRow(row)
		if err != nil {
			return nil, err
		}
		result = append(result, db.CronFleetJob{Job: job})
	}
	if len(result) == 0 {
		return result, nil
	}
	args := []any{}
	jobWhere := "j." + cronProjectPredicate(ctx, in.ProjectIDs, &args)
	if !in.IncludeDeleted {
		jobWhere += " AND j.deleted_at IS NULL"
	}
	lastRuns, err := a.lastRunsByJob(ctx, "", jobWhere, args)
	if err != nil {
		return nil, err
	}
	for i := range result {
		if run, ok := lastRuns[result[i].Job.UID]; ok {
			result[i].LastRun = &run
		}
	}
	return result, nil
}

func (a CronSQL) listJobs(ctx context.Context, in db.CronAllList) ([]cronRow, error) {
	args := []any{}
	query := cronDefinitionRead(true) + " WHERE d." + cronProjectPredicate(ctx, in.ProjectIDs, &args)
	if !in.IncludeDeleted {
		query += " AND d.deleted_at IS NULL"
	}
	query += " ORDER BY d.project_id,d.name,d.uid"
	return a.readCronRows(ctx, query, args...)
}
