package mcpserver

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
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

// CronJobsOutput lists job definitions; fleet reads add project labels.
type CronJobsOutput struct {
	Jobs     []generated.CronJob          `json:"jobs"`
	Projects []generated.CronFleetProject `json:"projects,omitempty"`
}

// CronRunsInput requests a bounded run history page. Values within one filter
// are alternatives; different filters all apply before paging.
type CronRunsInput struct {
	Project       *string  `json:"project,omitempty" jsonschema:"Project name; omit to read across the startup scope (a bound scope reads its project)"`
	Limit         *int64   `json:"limit,omitempty" jsonschema:"Results from 1 through 100; omit for 20"`
	BeforeUID     string   `json:"before_uid,omitempty" jsonschema:"next_before_uid from the preceding page"`
	JobUID        string   `json:"job_uid,omitempty"`
	Status        []string `json:"status,omitempty" jsonschema:"Run statuses to include: running, succeeded, failed, cancelled or unknown"`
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
		ids = make([]int64, 0, len(projects))
		for _, p := range projects {
			ids = append(ids, p.ID)
		}
	}
	return project, true, ids, nil
}

// cronFilterValues rejects a blank value outside a bound scope, where it
// would otherwise drop its filter, and omits it inside one.
func (h toolHandlers) cronFilterValues(name string, values []string) ([]string, error) {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			if h.options.Scope.Mode() == ScopeBound {
				continue
			}
			return nil, fmt.Errorf("%s values must not be blank", name)
		}
		out = append(out, value)
	}
	return out, nil
}

// cronRunFilters validates the run page request before any daemon call.
func (h toolHandlers) cronRunFilters(in CronRunsInput) (db.CronRunList, error) {
	limit := defaultResultLimit
	if in.Limit != nil {
		if *in.Limit < 1 || *in.Limit > maximumResultLimit {
			return db.CronRunList{}, errors.New("limit must be from 1 through 100")
		}
		limit = int(*in.Limit)
	}
	out := db.CronRunList{Limit: limit, BeforeUID: strings.TrimSpace(in.BeforeUID), CronRunFilters: db.CronRunFilters{JobUID: strings.TrimSpace(in.JobUID)}}
	var err error
	for _, field := range []struct {
		name   string
		values []string
		into   *[]string
	}{{"status", in.Status, &out.Statuses}, {"issue_uid", in.IssueUID, &out.IssueUIDs}, {"executor_label", in.ExecutorLabel, &out.ExecutorLabels}, {"teammate", in.Teammate, &out.Teammates}} {
		if *field.into, err = h.cronFilterValues(field.name, field.values); err != nil {
			return out, err
		}
	}
	for n := range out.IssueUIDs {
		out.IssueUIDs[n] = strings.TrimSpace(out.IssueUIDs[n])
	}
	if in.Since != nil {
		since, err := h.cronFilterValues("since", []string{*in.Since})
		if err != nil {
			return out, err
		}
		if len(since) > 0 {
			at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(since[0]))
			if err != nil || at.IsZero() {
				return out, errors.New("since must be a nonzero RFC 3339 instant")
			}
			out.Since = &at
		}
	}
	return out, nil
}

func (h toolHandlers) cronJobs(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronJobsInput) (*sdkmcp.CallToolResult, CronJobsOutput, error) {
	out := CronJobsOutput{Jobs: []generated.CronJob{}}
	project, fleet, ids, err := h.cronListScope(ctx, in.Project)
	switch {
	case err != nil:
		return nil, out, err
	case fleet && ids != nil && len(ids) == 0:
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
		out.Jobs = response.Jobs
	}
	for i := range out.Jobs {
		out.Jobs[i].Author = authorname.Display(out.Jobs[i].Author)
	}
	return successResult(), out, nil
}

func (h toolHandlers) cronRuns(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronRunsInput) (*sdkmcp.CallToolResult, CronRunsOutput, error) {
	out := CronRunsOutput{Runs: []generated.CronRun{}}
	query, err := h.cronRunFilters(in)
	if err != nil {
		return nil, out, err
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
	case fleet && ids != nil && len(ids) == 0:
		return successResult(), out, nil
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
