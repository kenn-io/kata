package api

import (
	"net/url"
	"slices"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/db"
)

// CronRunQuery applies the same filters on project and fleet history.
type CronRunQuery struct {
	Reason         string   `query:"reason" doc:"Structured reason code, or an exact legacy reason first line"`
	JobUID         string   `query:"job_uid"`
	Limit          int      `query:"limit" minimum:"0" maximum:"100"`
	BeforeUID      string   `query:"before_uid"`
	Statuses       []string `query:"status,explode" maxItems:"6" enum:"running,succeeded,failed,cancelled,unknown,skipped" doc:"List only runs with any of these statuses; repeat the parameter for several"`
	IssueUIDs      []string `query:"issue_uid,explode" doc:"Repeatable; matches any listed issue UID"`
	ExecutorLabels []string `query:"executor_label,explode" doc:"Repeatable; matches any listed executor label"`
	Teammates      []string `query:"teammate,explode" doc:"Repeatable; matches any listed teammate"`
	Since          []string `query:"since,explode" doc:"Inclusive recording time (created_at) as an RFC 3339 instant; when repeated, the latest applies"`
}

// Native validates and normalizes the request once, for storage and the
// filter echo.
func (in CronRunQuery) Native(projectID int64, projectIDs []int64) (db.CronRunList, error) {
	out := db.CronRunList{ProjectID: projectID, ProjectIDs: projectIDs, Limit: in.Limit, BeforeUID: in.BeforeUID,
		Reason: in.Reason, JobUID: in.JobUID, Statuses: in.Statuses, IssueUIDs: in.IssueUIDs, ExecutorLabels: in.ExecutorLabels, Teammates: in.Teammates,
	}
	for _, raw := range in.Since {
		at, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil || at.IsZero() {
			return out, NewError(400, "validation", "since must be a nonzero RFC 3339 instant", "", nil)
		}
		if out.Since == nil || at.After(*out.Since) {
			out.Since = &at
		}
	}
	normalized, err := db.NormalizeCronRunList(out)
	if err != nil {
		return out, NewError(400, "validation", err.Error(), "", nil)
	}
	return normalized, nil
}

// resolve reads every repeated filter value from the strictly parsed query,
// so no adapter can keep only the first value, and rejects a blank value
// instead of dropping that filter.
func (in *CronRunQuery) resolve(q url.Values) []error {
	for _, field := range []struct {
		name   string
		values *[]string
	}{{"status", &in.Statuses}, {"issue_uid", &in.IssueUIDs}, {"executor_label", &in.ExecutorLabels}, {"teammate", &in.Teammates}, {"since", &in.Since}} {
		if slices.Contains(q[field.name], "") {
			return []error{NewError(400, "validation", field.name+" values must be nonempty", "", nil)}
		}
		*field.values = slices.Clone(q[field.name])
	}
	return nil
}

// CronProjectSelection rejects an explicit empty project set before it can
// become an unrestricted fleet read.
type CronProjectSelection struct {
	ProjectIDs []int64 `query:"project_ids,explode"`
}

func (in *CronProjectSelection) resolve(q url.Values) []error {
	var err error
	if in.ProjectIDs, err = parseProjectIDs(q); err != nil {
		return []error{err}
	}
	return nil
}

// AllCronRunsRequest selects a bounded page across active authorized projects.
type AllCronRunsRequest struct {
	CronProjectSelection
	CronRunQuery
}

// Resolve preserves repeated parameters on adapters that bind only one value.
func (in *AllCronRunsRequest) Resolve(ctx huma.Context) []error {
	q, err := cronQueryValues(ctx)
	if err != nil {
		return []error{err}
	}
	return append(in.CronProjectSelection.resolve(q), in.CronRunQuery.resolve(q)...)
}

// CronJobStatusFilter selects jobs by the status of their latest run.
type CronJobStatusFilter struct {
	Statuses []string `query:"status,explode" maxItems:"7" enum:"running,succeeded,failed,cancelled,unknown,skipped,never_ran" doc:"List only jobs whose latest run has any of these statuses, or never_ran for jobs without runs; repeat the parameter for several"`
}

func (in *CronJobStatusFilter) resolve(q url.Values) []error {
	values := q["status"]
	if slices.Contains(values, "") {
		return []error{NewError(400, "validation", "status must not be empty", "", nil)}
	}
	if len(values) > 7 {
		return []error{NewError(400, "validation", "status must have at most 7 items", "", nil)}
	}
	for _, value := range values {
		switch value {
		case "running", "succeeded", "failed", "cancelled", "unknown", "skipped", "never_ran":
		default:
			return []error{NewError(400, "validation", "status must be one of running, succeeded, failed, cancelled, unknown, skipped, never_ran", "", nil)}
		}
	}
	in.Statuses = slices.Clone(values)
	return nil
}

// AllCronJobsRequest selects job definitions across active authorized projects.
type AllCronJobsRequest struct {
	CronProjectSelection
	CronJobStatusFilter
	IncludeDeleted bool `query:"include_deleted"`
}

// Resolve preserves all repeated project selectors and status filters.
func (in *AllCronJobsRequest) Resolve(ctx huma.Context) []error {
	q, err := cronQueryValues(ctx)
	if err != nil {
		return []error{err}
	}
	return append(in.CronProjectSelection.resolve(q), in.CronJobStatusFilter.resolve(q)...)
}

// CronFleetProject labels a project referenced by a fleet result.
type CronFleetProject struct {
	ID   int64  `json:"id"`
	UID  string `json:"uid"`
	Name string `json:"name"`
}

// AllCronRunsResponse adds project labels to an ordinary history page.
type AllCronRunsResponse struct {
	Body struct {
		Runs          []CronRun          `json:"runs"`
		NextBeforeUID string             `json:"next_before_uid,omitempty"`
		Filters       *db.CronRunFilters `json:"filters,omitempty"`
		Projects      []CronFleetProject `json:"projects"`
	}
}

// AllCronJobsResponse returns job definitions, their latest runs, and their project labels.
type AllCronJobsResponse struct {
	Body struct {
		Jobs     []CronJob          `json:"jobs"`
		LastRuns map[string]CronRun `json:"last_runs" doc:"Each listed job's latest run by creation time, then UID, keyed by job UID; a job that never ran has no entry"`
		Projects []CronFleetProject `json:"projects"`
	}
}

// URL.Query discards malformed pairs; ParseQuery must succeed before omission
// can mean an unrestricted selection or an absent predicate.
func cronQueryValues(ctx huma.Context) (url.Values, error) {
	requestURL := ctx.URL()
	q, err := url.ParseQuery(requestURL.RawQuery)
	if err != nil {
		return nil, NewError(400, "validation", "invalid query encoding", "", nil)
	}
	return q, nil
}
