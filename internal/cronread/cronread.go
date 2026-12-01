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
	out := &generated.ListCronRunsQuery{Limit: new(int64(in.Limit)), BeforeUID: optional(in.BeforeUID), JobUID: optional(in.JobUID), Status: in.Statuses, IssueUID: in.IssueUIDs, ExecutorLabel: in.ExecutorLabels, Teammate: in.Teammates}
	if in.Since != nil {
		out.Since = []string{in.Since.Format(time.RFC3339Nano)}
	}
	return out
}

// FleetQuery sends the same predicates to the fleet route, narrowed to ids
// when they are not nil.
func FleetQuery(q *generated.ListCronRunsQuery, ids []int64) *generated.ListAllCronRunsQuery {
	return &generated.ListAllCronRunsQuery{ProjectIds: ids, JobUID: q.JobUID, Limit: q.Limit, BeforeUID: q.BeforeUID, Status: q.Status, IssueUID: q.IssueUID, ExecutorLabel: q.ExecutorLabel, Teammate: q.Teammate, Since: q.Since}
}

// VerifyFilters checks a run page's filter echo against the normalized
// filters sent. An older daemon ignores query parameters it does not know,
// so a missing or different echo means the page is unfiltered. Unfiltered
// and job-only reads need no echo; unknown echo fields are ignored.
func VerifyFilters(raw []byte, want db.CronRunFilters) error {
	want = withoutEmptyLists(want)
	if reflect.DeepEqual(want, db.CronRunFilters{JobUID: want.JobUID}) {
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
