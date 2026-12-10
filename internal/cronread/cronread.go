// Package cronread builds cron job-list and run-list queries for the CLI and
// MCP clients.
package cronread

import (
	"fmt"
	"slices"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/pkg/client/generated"
)

// HasFleetRunFilters reports whether f uses any run filter introduced with
// cron.APIVersionFleetReads (issue_uid, executor_label, teammate, or since).
func HasFleetRunFilters(f db.CronRunFilters) bool {
	return len(f.IssueUIDs) > 0 || len(f.ExecutorLabels) > 0 || len(f.Teammates) > 0 || f.Since != nil
}

// JobStatuses validates and canonicalizes latest-run status filters for project
// and fleet job lists.
func JobStatuses[T ~string](raw []string) ([]T, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]T, 0, len(raw))
	for _, value := range raw {
		switch value {
		case "running", "succeeded", "failed", "cancelled", "unknown", "skipped", "never_ran":
			out = append(out, T(value))
		default:
			return nil, fmt.Errorf("status %q must be one of running, succeeded, failed, cancelled, unknown, skipped, never_ran", value)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// ProjectQuery serializes a list from db.NormalizeCronRunList, omitting
// absent predicates.
func ProjectQuery(in db.CronRunList) *generated.ListCronRunsQuery {
	out := &generated.ListCronRunsQuery{Limit: new(int64(in.Limit)), Status: statuses[generated.ListCronRunsQueryStatus](in.Statuses), IssueUID: in.IssueUIDs, ExecutorLabel: in.ExecutorLabels, Teammate: in.Teammates}
	if in.Reason != "" {
		out.Reason = &in.Reason
	}
	if in.BeforeUID != "" {
		out.BeforeUID = &in.BeforeUID
	}
	if in.JobUID != "" {
		out.JobUID = &in.JobUID
	}
	if in.Since != nil {
		out.Since = []string{in.Since.Format(time.RFC3339Nano)}
	}
	return out
}

// statuses converts run statuses between the generated query enums, which
// share the same string values.
func statuses[T ~string, S ~string](in []S) []T {
	if in == nil {
		return nil
	}
	out := make([]T, len(in))
	for i, status := range in {
		out[i] = T(status)
	}
	return out
}

// FleetQuery sends the same predicates to the fleet route, narrowed to ids
// when they are not nil.
func FleetQuery(q *generated.ListCronRunsQuery, ids []int64) *generated.ListAllCronRunsQuery {
	return &generated.ListAllCronRunsQuery{ProjectIds: ids, Reason: q.Reason, JobUID: q.JobUID, Limit: q.Limit, BeforeUID: q.BeforeUID, Status: statuses[generated.ListAllCronRunsQueryStatus](q.Status), IssueUID: q.IssueUID, ExecutorLabel: q.ExecutorLabel, Teammate: q.Teammate, Since: q.Since}
}
