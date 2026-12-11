package db

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/cron"
)

// CronAllList selects active projects and a job tombstone policy.
type CronAllList struct {
	ProjectIDs     []int64
	IncludeDeleted bool
}

// CronFleetJob pairs a job definition with its latest run for fleet listings.
type CronFleetJob struct {
	Job     CronJob
	LastRun *CronRunView
}

// CronRunFilters are the predicates applied to a history page, as echoed in
// run responses. Values within a field are alternatives; fields intersect.
// Pagination and authorization scope are deliberately separate from filters.
type CronRunFilters struct {
	Statuses       []string   `json:"status,omitempty"`
	Reason         string     `json:"reason,omitempty"`
	JobUID         string     `json:"job_uid,omitempty"`
	IssueUIDs      []string   `json:"issue_uid,omitempty"`
	ExecutorLabels []string   `json:"executor_label,omitempty"`
	Teammates      []string   `json:"teammate,omitempty"`
	Since          *time.Time `json:"since,omitempty"`
}

// NormalizeCronRunList validates a run page request with the observe path's
// rules and puts it in canonical form: uppercase UIDs, sorted distinct
// filter values and a UTC since instant. The API, storage and clients share it.
func NormalizeCronRunList(in CronRunList) (CronRunList, error) {
	invalid := func(message string) (CronRunList, error) {
		return CronRunList{}, fmt.Errorf("%w: %s", cron.ErrInvalid, message)
	}
	if in.Limit < 0 {
		return invalid("negative limit")
	}
	if in.Limit == 0 || in.Limit > 100 {
		in.Limit = 100
	}
	if in.ProjectID < 0 || (in.ProjectID > 0 && in.ProjectIDs != nil) || slices.ContainsFunc(in.ProjectIDs, func(id int64) bool { return id <= 0 }) {
		return invalid("select one positive project ID or a set of them")
	}
	in.JobUID, in.BeforeUID = strings.ToUpper(in.JobUID), strings.ToUpper(in.BeforeUID)
	in.IssueUIDs = slices.Clone(in.IssueUIDs)
	for n := range in.IssueUIDs {
		in.IssueUIDs[n] = strings.ToUpper(in.IssueUIDs[n])
	}
	for _, id := range append([]string{in.JobUID, in.BeforeUID}, in.IssueUIDs...) {
		if id != "" && !cronUID(id) {
			return invalid("invalid run filter UID or cursor")
		}
	}
	if slices.Contains(in.IssueUIDs, "") {
		return invalid("issue_uid values must be nonempty")
	}
	if in.Reason != "" && !cron.ValidReason(in.Reason) {
		return invalid("invalid reason")
	}
	for _, check := range []struct {
		values   []string
		validate func(string) error
	}{{in.Statuses, validateCronRunStatus}, {in.ExecutorLabels, validateCronRunLabel}, {in.Teammates, validateCronRunTeammate}} {
		for _, value := range check.values {
			if err := check.validate(value); err != nil {
				return CronRunList{}, err
			}
		}
	}
	in.Statuses, in.IssueUIDs, in.ExecutorLabels, in.Teammates = sortedSet(in.Statuses), sortedSet(in.IssueUIDs), sortedSet(in.ExecutorLabels), sortedSet(in.Teammates)
	if in.Since != nil {
		at := in.Since.UTC()
		if at.IsZero() || at.Year() < 0 || at.Year() > 9999 {
			return invalid("invalid since instant")
		}
		in.Since = &at
	}
	return in, nil
}

func sortedSet[T cmp.Ordered](values []T) []T {
	out := slices.Clone(values)
	slices.Sort(out)
	return slices.Compact(out)
}

// cronProjectPredicate is shared by fleet jobs, runs and cursor lookups. The
// authorized boundary is applied before ordering, limiting or cursor hydration.
func cronProjectPredicate(ctx context.Context, ids []int64, args *[]any) string {
	bind := func(value any) string { *args = append(*args, value); return fmt.Sprintf("$%d", len(*args)) }
	query := "project_id IN (SELECT id FROM projects WHERE deleted_at IS NULL AND name<>" + bind(SystemProjectName) + " AND " + AuthorizedProjectPredicate(ctx, "uid", bind)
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
func (a CronSQL) AllJobs(ctx context.Context, in CronAllList) ([]CronFleetJob, error) {
	rows, err := a.listJobs(ctx, in)
	if err != nil {
		return nil, err
	}
	result := make([]CronFleetJob, 0, len(rows))
	for _, row := range rows {
		job, err := jobFromRow(row)
		if err != nil {
			return nil, err
		}
		result = append(result, CronFleetJob{Job: job})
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

func (a CronSQL) listJobs(ctx context.Context, in CronAllList) ([]cronRow, error) {
	args := []any{}
	query := cronDefinitionRead(true) + " WHERE d." + cronProjectPredicate(ctx, in.ProjectIDs, &args)
	if !in.IncludeDeleted {
		query += " AND d.deleted_at IS NULL"
	}
	query += " ORDER BY d.project_id,d.name,d.uid"
	return a.readCronRows(ctx, query, args...)
}
