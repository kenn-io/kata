package commands

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cronread"
	"go.kenn.io/kata/internal/db"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// addFleetFlags registers --all on job and run lists, job status filtering, and
// the run filters.
func (o *cronCLIOptions) addFleetFlags(command *cobra.Command) {
	command.Flags().BoolVar(&o.allProjects, "all", false, "list across all non-archived projects; ignores the workspace project")
	if o.resource == "job" {
		command.Flags().StringArrayVar(&o.status, "status", nil, "list only jobs whose latest run has any of these statuses (running, succeeded, failed, cancelled, unknown, skipped, never_ran); repeat or comma-separate")
		return
	}
	command.Flags().StringArrayVar(&o.teammates, "by-teammate", nil, "list only runs recorded for this teammate (repeatable); the root --teammate attribution flag never filters")
	command.Flags().StringArrayVar(&o.issueUIDs, "issue-uid", nil, "list only runs for this issue UID (repeatable)")
	command.Flags().StringArrayVar(&o.executorLabels, "executor-label", nil, "list only runs with this executor label (repeatable)")
	command.Flags().StringVar(&o.since, "since", "", "list only runs recorded at or after this RFC 3339 instant")
	command.Long += "\nRepeated values of one filter are alternatives; different filters all apply before paging. --by-teammate filters runs by teammate; the root --teammate attribution flag and KATA_TEAMMATE never filter."
}

// checkFleetFlags rejects a conflicting scope or an explicitly blank filter
// before the daemon is dialed, so a blank value never widens the read.
func (o *cronCLIOptions) checkFleetFlags(cmd *cobra.Command) error {
	if o.allProjects && strings.TrimSpace(cli.Flags.Project) != "" {
		return cronCLIValidation("--all and --project are mutually exclusive")
	}
	if o.resource == "job" && o.action == "list" {
		if cmd.Flags().Changed("status") && slices.ContainsFunc(o.status, func(value string) bool { return strings.TrimSpace(value) == "" }) {
			return cronCLIValidation("--status must not be empty")
		}
		return nil
	}
	if o.resource != "run" || o.action != "list" {
		return nil
	}
	for name, values := range map[string][]string{"status": o.status, "issue-uid": o.issueUIDs, "executor-label": o.executorLabels, "since": {o.since}, "by-teammate": o.teammates} {
		if cmd.Flags().Changed(name) && slices.ContainsFunc(values, func(value string) bool { return strings.TrimSpace(value) == "" }) {
			return cronCLIValidation("--" + name + " must not be empty")
		}
	}
	return nil
}

// runList normalizes the run page filters before the daemon is dialed; the
// project travels in the request path, not in the list.
func (o *cronCLIOptions) runList(cmd *cobra.Command) (db.CronRunList, error) {
	checked, err := cronRunStatuses(o.status)
	if err != nil {
		return db.CronRunList{}, cronCLIValidation(err.Error())
	}
	var statuses []string
	for _, status := range checked {
		statuses = append(statuses, string(status))
	}
	in := db.CronRunList{Limit: int(o.limit), BeforeUID: o.beforeUID,
		Reason: o.reason, JobUID: o.jobUID, Statuses: statuses, IssueUIDs: o.issueUIDs, ExecutorLabels: o.executorLabels,
	}
	// Only the local --by-teammate flag filters a read; the root --teammate
	// attribution flag and KATA_TEAMMATE never do.
	if cmd.Flags().Changed("by-teammate") {
		in.Teammates = o.teammates
	}
	if o.since != "" {
		var at time.Time
		at, err = time.Parse(time.RFC3339Nano, o.since)
		if err != nil || at.IsZero() {
			return in, cronCLIValidation("--since must be an RFC 3339 instant")
		}
		in.Since = &at
	}
	normalized, err := db.NormalizeCronRunList(in)
	if err != nil {
		return in, cronCLIValidation(err.Error())
	}
	return normalized, nil
}

func (o cronCLIOptions) callJobList(ctx context.Context, c *kataclient.Client, projectID int64, include *string) ([]byte, error) {
	if !o.allProjects {
		statuses, err := cronread.JobStatuses[generated.ListCronJobsQueryStatus](o.jobStatuses)
		if err != nil {
			return nil, cronCLIValidation(err.Error())
		}
		response, err := c.ListCronJobsWithResponse(ctx, &generated.ListCronJobsRequestOptions{PathParams: &generated.ListCronJobsPath{ProjectID: projectID}, Query: &generated.ListCronJobsQuery{IncludeDeleted: &o.includeDeleted, Status: statuses, Include: include}})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, err)
		}
		return cli.CronCLIResponse(response.StatusCode, response.Body, err)
	}
	statuses, err := cronread.JobStatuses[generated.ListAllCronJobsQueryStatus](o.jobStatuses)
	if err != nil {
		return nil, cronCLIValidation(err.Error())
	}
	response, err := c.ListAllCronJobsWithResponse(ctx, &generated.ListAllCronJobsRequestOptions{Query: &generated.ListAllCronJobsQuery{IncludeDeleted: &o.includeDeleted, Status: statuses}})
	if response == nil {
		return nil, cli.ExternalCLITransportError(response, err)
	}
	return cli.CronCLIResponse(response.StatusCode, response.Body, err)
}

func (o cronCLIOptions) callRunList(ctx context.Context, c *kataclient.Client, projectID int64) ([]byte, error) {
	query := cronread.ProjectQuery(o.runQuery)
	if o.allProjects {
		response, callErr := c.ListAllCronRunsWithResponse(ctx, &generated.ListAllCronRunsRequestOptions{Query: cronread.FleetQuery(query, nil)})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, callErr)
		}
		return cli.CronCLIResponse(response.StatusCode, response.Body, callErr)
	}
	response, callErr := c.ListCronRunsWithResponse(ctx, &generated.ListCronRunsRequestOptions{PathParams: &generated.ListCronRunsPath{ProjectID: projectID}, Query: query})
	if response == nil {
		return nil, cli.ExternalCLITransportError(response, callErr)
	}
	return cli.CronCLIResponse(response.StatusCode, response.Body, callErr)
}
