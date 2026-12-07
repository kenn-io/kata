// Package cronread builds cron run-list queries for the CLI and MCP clients
// and detects daemons that ignore run filters.
package cronread

import (
	"encoding/json/v2"
	"errors"
	"reflect"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/pkg/client/generated"
)

func optional(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// ProjectQuery serializes a list from db.NormalizeCronRunList, omitting
// absent predicates.
func ProjectQuery(in db.CronRunList) *generated.ListCronRunsQuery {
	out := &generated.ListCronRunsQuery{Reason: optional(in.Reason), Limit: new(int64(in.Limit)), BeforeUID: optional(in.BeforeUID), JobUID: optional(in.JobUID), Status: statuses[generated.ListCronRunsQueryStatus](in.Statuses), IssueUID: in.IssueUIDs, ExecutorLabel: in.ExecutorLabels, Teammate: in.Teammates}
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

// VerifyFilters checks a run page's filter echo against the normalized
// filters sent. A daemon older than the fleet reads ignores the issue,
// executor label, teammate and since filters, so a missing or different echo
// means the page is unfiltered. Reads without those filters need no echo:
// callers check the daemon version for status and reason. Unknown echo fields
// are ignored.
func VerifyFilters(raw []byte, want db.CronRunFilters) error {
	want = withoutEmptyLists(want)
	if want.IssueUIDs == nil && want.ExecutorLabels == nil && want.Teammates == nil && want.Since == nil {
		return nil
	}
	unsupported := errors.New("daemon does not support cron run filters; upgrade the daemon")
	var body struct {
		Filters *db.CronRunFilters `json:"filters"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || body.Filters == nil {
		return unsupported
	}
	got := withoutEmptyLists(*body.Filters)
	if (got.Since == nil) != (want.Since == nil) || (got.Since != nil && !got.Since.Equal(*want.Since)) {
		return unsupported
	}
	got.Since, want.Since = nil, nil
	if !reflect.DeepEqual(got, want) {
		return unsupported
	}
	return nil
}

// withoutEmptyLists treats an empty value list and an omitted one alike.
func withoutEmptyLists(in db.CronRunFilters) db.CronRunFilters {
	for _, values := range []*[]string{&in.Statuses, &in.IssueUIDs, &in.ExecutorLabels, &in.Teammates} {
		if len(*values) == 0 {
			*values = nil
		}
	}
	return in
}
