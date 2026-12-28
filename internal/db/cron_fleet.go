package db

import (
	"cmp"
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
		if id != "" && !CronUID(id) {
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
