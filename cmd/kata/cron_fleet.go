package main

import (
	"context"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/cronread"
	"go.kenn.io/kata/internal/db"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// addFleetFlags registers --all on job and run lists and the run filters.
func (o *cronCLIOptions) addFleetFlags(command *cobra.Command) {
	command.Flags().BoolVar(&o.allProjects, "all", false, "list across all non-archived projects; ignores the workspace project")
	if o.resource != "run" {
		return
	}
	command.Flags().StringArrayVar(&o.statuses, "status", nil, "run status: running, succeeded, failed, cancelled or unknown (repeatable)")
	command.Flags().StringArrayVar(&o.issueUIDs, "issue-uid", nil, "list only runs for this issue UID (repeatable)")
	command.Flags().StringArrayVar(&o.executorLabels, "executor-label", nil, "list only runs with this executor label (repeatable)")
	command.Flags().StringVar(&o.since, "since", "", "list only runs recorded at or after this RFC 3339 instant")
	command.Long += "\nRepeated values of one filter are alternatives; different filters all apply before paging. --teammate filters runs only when given; KATA_TEAMMATE does not."
}

// checkFleetFlags rejects a conflicting scope or an explicitly blank filter
// before the daemon is dialed, so a blank value never widens the read.
func (o *cronCLIOptions) checkFleetFlags(cmd *cobra.Command) error {
	if o.allProjects && strings.TrimSpace(flags.Project) != "" {
		return cronCLIValidation("--all and --project are mutually exclusive")
	}
	if o.resource != "run" || o.action != "list" {
		return nil
	}
	teammate, _ := cmd.Flags().GetString("teammate")
	for name, values := range map[string][]string{"status": o.statuses, "issue-uid": o.issueUIDs, "executor-label": o.executorLabels, "since": {o.since}, "teammate": {teammate}} {
		if cmd.Flags().Changed(name) {
			for _, value := range values {
				if strings.TrimSpace(value) == "" {
					return cronCLIValidation("--" + name + " must not be empty")
				}
			}
		}
	}
	return nil
}

// runList normalizes the run page request for projectID, or for the fleet
// when projectID is 0.
func (o *cronCLIOptions) runList(cmd *cobra.Command, projectID int64) (db.CronRunList, error) {
	in := db.CronRunList{ProjectID: projectID, Limit: int(o.limit), BeforeUID: o.beforeUID, CronRunFilters: db.CronRunFilters{
		JobUID: o.jobUID, Statuses: o.statuses, IssueUIDs: o.issueUIDs, ExecutorLabels: o.executorLabels,
	}}
	// The persistent --teammate flag is also write attribution. Only an
	// explicit flag filters a read; KATA_TEAMMATE never does.
	if cmd.Flags().Changed("teammate") {
		teammate, _ := cmd.Flags().GetString("teammate")
		in.Teammates = []string{teammate}
	}
	if o.since != "" {
		at, err := time.Parse(time.RFC3339Nano, o.since)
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

func (o cronCLIOptions) callJobList(ctx context.Context, c *kataclient.Client, projectID int64) ([]byte, error) {
	if !o.allProjects {
		response, err := c.ListCronJobsWithResponse(ctx, &generated.ListCronJobsRequestOptions{PathParams: &generated.ListCronJobsPath{ProjectID: projectID}, Query: &generated.ListCronJobsQuery{IncludeDeleted: &o.includeDeleted}})
		if response == nil {
			return nil, externalCLITransportError(response, err)
		}
		return cronCLIResponse(response.StatusCode, response.Body, err)
	}
	response, err := c.ListAllCronJobsWithResponse(ctx, &generated.ListAllCronJobsRequestOptions{Query: &generated.ListAllCronJobsQuery{IncludeDeleted: &o.includeDeleted}})
	if response == nil {
		return nil, externalCLITransportError(response, err)
	}
	return cronCLIResponse(response.StatusCode, response.Body, err)
}

func (o cronCLIOptions) callRunList(ctx context.Context, c *kataclient.Client, projectID int64) ([]byte, error) {
	query := cronread.ProjectQuery(o.runQuery)
	var raw []byte
	var err error
	if o.allProjects {
		response, callErr := c.ListAllCronRunsWithResponse(ctx, &generated.ListAllCronRunsRequestOptions{Query: cronread.FleetQuery(query, nil)})
		if response == nil {
			return nil, externalCLITransportError(response, callErr)
		}
		raw, err = cronCLIResponse(response.StatusCode, response.Body, callErr)
	} else {
		response, callErr := c.ListCronRunsWithResponse(ctx, &generated.ListCronRunsRequestOptions{PathParams: &generated.ListCronRunsPath{ProjectID: projectID}, Query: query})
		if response == nil {
			return nil, externalCLITransportError(response, callErr)
		}
		raw, err = cronCLIResponse(response.StatusCode, response.Body, callErr)
	}
	if err != nil {
		return nil, err
	}
	if err := cronread.VerifyFilters(raw, o.runQuery.CronRunFilters); err != nil {
		return nil, cronCLIValidation(err.Error())
	}
	return raw, nil
}
