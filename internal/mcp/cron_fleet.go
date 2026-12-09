package mcpserver

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/authorname"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/cronread"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/pkg/client/generated"
)

// CronJobsInput lists job definitions in one project or across the startup
// scope.
type CronJobsInput struct {
	Project        *string `json:"project,omitempty" jsonschema:"Project name; omit to list across the startup scope (a bound scope reads its project)"`
	IncludeDeleted bool    `json:"include_deleted,omitempty"`
}

// CronJobsOutput lists job definitions. Project reads keep the project's
// cron controls and pause state; fleet reads add project labels instead.
type CronJobsOutput struct {
	Jobs         []generated.CronJob                                                           `json:"jobs"`
	Controls     []string                                                                      `json:"controls,omitempty"`
	Passovers    map[string]*generated.ListCronJobsResponseBody_Passovers_AdditionalProperties `json:"passovers"`
	ProjectPause *generated.ListCronJobsResponseBody_ProjectPause                              `json:"project_pause"`
	Projects     []generated.CronFleetProject                                                  `json:"projects,omitempty"`
}

// CronRunsInput requests a bounded run history page. Values within one filter
// are alternatives; different filters all apply before paging.
type CronRunsInput struct {
	Project       *string  `json:"project,omitempty" jsonschema:"Project name; omit to read across the startup scope (a bound scope reads its project)"`
	Limit         *int64   `json:"limit,omitempty" jsonschema:"Results from 1 through 100; omit for 20"`
	BeforeUID     string   `json:"before_uid,omitempty" jsonschema:"next_before_uid from the preceding page"`
	JobUID        string   `json:"job_uid,omitempty"`
	Status        []string `json:"status,omitempty" jsonschema:"Run statuses to include: running, succeeded, failed, cancelled, unknown or skipped"`
	Reason        string   `json:"reason,omitempty" jsonschema:"Reason code; matches structured evidence first, then an exact legacy reason line"`
	IssueUID      []string `json:"issue_uid,omitempty" jsonschema:"Issue UIDs to include"`
	ExecutorLabel []string `json:"executor_label,omitempty" jsonschema:"Executor labels to include"`
	Teammate      []string `json:"teammate,omitempty" jsonschema:"Teammate names to include; never inherits the attribution default"`
	Since         *string  `json:"since,omitempty" jsonschema:"Runs recorded at or after this RFC 3339 instant"`
}

// CronRunsOutput is a run history page with its applied filters; fleet reads
// add project labels.
type CronRunsOutput struct {
	Runs          []generated.CronRun          `json:"runs"`
	NextBeforeUID *string                      `json:"next_before_uid,omitempty"`
	Filters       *db.CronRunFilters           `json:"filters,omitempty"`
	Projects      []generated.CronFleetProject `json:"projects,omitempty"`
}

// cronListScope picks a list's projects. A bound scope or a named project
// reads one project. Otherwise the read spans the startup scope through the
// fleet route: ids narrows an allowlist and is nil for every project the
// daemon authorizes, so an all-project read needs no catalog request.
func (h toolHandlers) cronListScope(ctx context.Context, selector *string) (project ProjectIdentity, fleet bool, ids []int64, err error) {
	bound := h.options.Scope.Mode() == ScopeBound
	named := selector != nil && strings.TrimSpace(*selector) != ""
	if selector != nil && !named && !bound {
		return project, false, nil, errors.New("project must not be blank; omit it to read across the startup scope")
	}
	if bound || named {
		name := ""
		if named {
			name = *selector
		}
		project, err = h.createTarget(ctx, name)
		return project, false, nil, err
	}
	supported, err := h.daemonSupportsAPIVersion(ctx, cron.APIVersionFleetReads)
	if err != nil {
		return project, false, nil, err
	}
	if !supported {
		return project, false, nil, fmt.Errorf("cross-project cron reads require daemon API %s or newer; upgrade the daemon", cron.APIVersionFleetReads)
	}
	if h.options.Scope.Mode() == ScopeAllowlist {
		projects, err := h.options.Scope.Projects(ctx, h.options.Client, false)
		if err != nil {
			return project, false, nil, err
		}
		for _, p := range projects {
			ids = append(ids, p.ID)
		}
	}
	return project, true, ids, nil
}

// restrictCronFleetSchema makes explicit null, empty or blank selectors and
// filters invalid. Each would otherwise decode as an omitted predicate and
// widen the read, so a present value must say something.
func restrictCronFleetSchema(schema *jsonschema.Schema) {
	if project := schema.Properties["project"]; project != nil {
		project.Type, project.Types = "string", nil
	}
	one := 1
	for _, name := range []string{"status", "issue_uid", "executor_label", "teammate"} {
		if field := schema.Properties[name]; field != nil {
			field.Type, field.Types, field.MinItems = "array", nil, &one
			field.Items.Pattern = `\S`
		}
	}
	if since := schema.Properties["since"]; since != nil {
		since.Type, since.Types, since.Pattern = "string", nil, `\S`
	}
}

// cronRunFilters validates the run page request before any daemon call. The
// kata.cron_runs input schema has already rejected null, empty and blank
// filters, so every filter present here is a predicate.
func cronRunFilters(in CronRunsInput) (db.CronRunList, error) {
	if in.Reason != "" && !cron.ValidReason(in.Reason) {
		return db.CronRunList{}, errors.New("invalid reason code")
	}
	limit := defaultResultLimit
	if in.Limit != nil {
		if *in.Limit < 1 || *in.Limit > maximumResultLimit {
			return db.CronRunList{}, errors.New("limit must be from 1 through 100")
		}
		limit = int(*in.Limit)
	}
	out := db.CronRunList{Limit: limit, BeforeUID: strings.TrimSpace(in.BeforeUID), JobUID: strings.TrimSpace(in.JobUID), Reason: in.Reason, Statuses: compactStrings(in.Status), ExecutorLabels: in.ExecutorLabel, Teammates: compactStrings(in.Teammate), IssueUIDs: compactStrings(in.IssueUID)}
	if in.Since != nil {
		at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*in.Since))
		if err != nil || at.IsZero() {
			return out, errors.New("since must be a nonzero RFC 3339 instant")
		}
		out.Since = &at
	}
	return out, nil
}

func (h toolHandlers) cronJobs(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronJobsInput) (*sdkmcp.CallToolResult, CronJobsOutput, error) {
	out := CronJobsOutput{Jobs: []generated.CronJob{}}
	project, fleet, ids, err := h.cronListScope(ctx, in.Project)
	switch {
	case err != nil:
		return nil, out, err
	case fleet:
		response, err := h.options.Client.ListAllCronJobs(ctx, &generated.ListAllCronJobsRequestOptions{Query: &generated.ListAllCronJobsQuery{ProjectIds: ids, IncludeDeleted: &in.IncludeDeleted}})
		if err != nil {
			return nil, out, err
		}
		out.Jobs, out.Projects = response.Jobs, response.Projects
	default:
		response, err := h.options.Client.ListCronJobs(ctx, &generated.ListCronJobsRequestOptions{PathParams: &generated.ListCronJobsPath{ProjectID: project.ID}, Query: &generated.ListCronJobsQuery{IncludeDeleted: &in.IncludeDeleted}})
		if err != nil {
			return nil, out, err
		}
		out.Jobs, out.Controls, out.Passovers, out.ProjectPause = response.Jobs, response.Controls, response.Passovers, response.ProjectPause
	}
	displayCronJobs(out.Jobs)
	return successResult(), out, nil
}

func (h toolHandlers) cronRuns(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronRunsInput) (*sdkmcp.CallToolResult, CronRunsOutput, error) {
	out := CronRunsOutput{Runs: []generated.CronRun{}}
	query, err := cronRunFilters(in)
	if err != nil {
		return nil, out, err
	}
	if query.Reason != "" {
		if err := h.requireDaemonAPI(ctx, api.CronRunReasonAPIVersion, "cron run reason filtering"); err != nil {
			return nil, out, err
		}
	}
	if len(query.Statuses) > 0 {
		if err := h.requireDaemonAPI(ctx, cron.APIVersionRunStatusFilter, "cron run status filtering"); err != nil {
			return nil, out, err
		}
	}
	project, fleet, ids, err := h.cronListScope(ctx, in.Project)
	if err != nil {
		return nil, out, err
	}
	query.ProjectID, query.ProjectIDs = project.ID, ids
	if query, err = db.NormalizeCronRunList(query); err != nil {
		return nil, out, err
	}
	out.Filters = &query.CronRunFilters
	request := cronread.ProjectQuery(query)
	var page any
	switch {
	case fleet:
		response, err := h.options.Client.ListAllCronRuns(ctx, &generated.ListAllCronRunsRequestOptions{Query: cronread.FleetQuery(request, ids)})
		if err != nil {
			return nil, out, err
		}
		page, out.Runs, out.NextBeforeUID, out.Projects = response, response.Runs, response.NextBeforeUID, response.Projects
	default:
		response, err := h.options.Client.ListCronRuns(ctx, &generated.ListCronRunsRequestOptions{PathParams: &generated.ListCronRunsPath{ProjectID: project.ID}, Query: request})
		if err != nil {
			return nil, out, err
		}
		page, out.Runs, out.NextBeforeUID = response, response.Runs, response.NextBeforeUID
	}
	raw, err := json.Marshal(page)
	if err != nil {
		return nil, out, err
	}
	if err := cronread.VerifyFilters(raw, query.CronRunFilters); err != nil {
		return nil, out, err
	}
	for i := range out.Runs {
		out.Runs[i].Actor = authorname.Display(out.Runs[i].Actor)
	}
	return successResult(), out, nil
}
