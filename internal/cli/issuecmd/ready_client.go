package issuecmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

type readyIssueForCLI struct {
	Status              string         `json:"status"`
	AssignmentExpiresOn *string        `json:"assignment_expires_on,omitempty"`
	Raw                 jsontext.Value `json:"-"`
	ProjectID           int64          `json:"project_id"`
	ProjectName         string         `json:"project_name"`
	ShortID             string         `json:"short_id"`
	Title               string         `json:"title"`
	Owner               *string        `json:"owner,omitempty"`
	Priority            *int64         `json:"priority,omitzero"`
	Labels              []string       `json:"labels"`
}

type readyOptions struct {
	Limit    int
	All      bool
	Unowned  bool
	Owner    string
	Labels   []string
	NoLabels []string

	PriorityFirst                  bool
	AllowUnboundedPriorityFallback bool
}

type readyResultForCLI struct {
	Raw    jsontext.Value
	Issues []readyIssueForCLI
}

func validateIssueFilters(cmd *cobra.Command, owner string, labels, noLabels []string) error {
	if cmd.Flags().Changed("owner") && strings.TrimSpace(owner) == "" {
		return &cli.Error{Message: "--owner must not be empty", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	if cmd.Flags().Changed("label") && len(labels) == 0 {
		return &cli.Error{Message: "--label must not be empty", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	if cmd.Flags().Changed("no-label") && len(noLabels) == 0 {
		return &cli.Error{Message: "--no-label must not be empty", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	return normalizeLabelFilters(labels, noLabels)
}

func (o readyOptions) validate(cmd *cobra.Command) error {
	if o.Limit < 0 {
		return &cli.Error{Message: "--limit must be non-negative", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	if o.Unowned && strings.TrimSpace(o.Owner) != "" {
		return &cli.Error{Message: "--unowned and --owner are mutually exclusive", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	if o.All && (strings.TrimSpace(cli.Flags.Project) != "" || strings.TrimSpace(cli.Flags.Workspace) != "") {
		return &cli.Error{
			Message:  "--all is mutually exclusive with --project and --workspace",
			Kind:     cli.KindUsage,
			ExitCode: cli.ExitUsage,
		}
	}
	return validateIssueFilters(cmd, o.Owner, o.Labels, o.NoLabels)
}

func (o readyOptions) fetch(cmd *cobra.Command) (readyResultForCLI, error) {
	o.Owner = strings.TrimSpace(o.Owner)
	if err := o.validate(cmd); err != nil {
		return readyResultForCLI{}, err
	}

	ctx := cmd.Context()
	ctx, baseURL, err := cli.EnsureDaemonContext(ctx)
	if err != nil {
		return readyResultForCLI{}, err
	}
	client, err := cli.HTTPClientFor(ctx, baseURL)
	if err != nil {
		return readyResultForCLI{}, err
	}
	if o.PriorityFirst {
		if err := cli.RequireDaemonAPIVersion(ctx, client, baseURL,
			cli.APIVersionReadyPrioritySort, "priority-ordered ready"); err != nil {
			if cliErr, ok := errors.AsType[*cli.Error](err); !o.AllowUnboundedPriorityFallback || !ok || cliErr.Code != "daemon_api_too_old" {
				return readyResultForCLI{}, err
			}
			// Only next selects from the full queue locally on older daemons.
			// An explicit ready sort never drops the requested limit.
			o.PriorityFirst = false
			o.Limit = 0
		}
	}
	if !o.PriorityFirst && o.All && (o.Unowned || o.Owner != "" || len(o.Labels) > 0 || len(o.NoLabels) > 0) {
		if err := cli.RequireDaemonAPIVersion(ctx, client, baseURL,
			cli.APIVersionReadyAndSearchFilters, "filtered ready --all"); err != nil {
			return readyResultForCLI{}, err
		}
	}

	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return readyResultForCLI{}, err
	}
	params := &generated.ReadyIssuesQuery{Label: o.Labels, ExcludeLabel: o.NoLabels}
	if o.PriorityFirst {
		params.Sort = new(generated.Priority)
	}
	if o.Limit > 0 {
		params.Limit = new(int64(o.Limit))
	}
	if o.Unowned {
		params.Unowned = &o.Unowned
	}
	if o.Owner != "" {
		params.Owner = &o.Owner
	}
	if o.All {
		response, callErr := apiClient.ReadyIssuesGlobalWithResponse(ctx, &generated.ReadyIssuesGlobalRequestOptions{
			Query: &generated.ReadyIssuesGlobalQuery{
				Sort: (*generated.ReadyIssuesGlobalQuerySort)(params.Sort), Limit: params.Limit,
				Unowned: params.Unowned, Owner: params.Owner, Label: params.Label, ExcludeLabel: params.ExcludeLabel,
			},
		})
		if response == nil {
			return readyResultForCLI{}, cli.ExternalCLITransportError(response, callErr)
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return readyResultForCLI{}, err
		}
		return decodeReadyResult(response.Body)
	}
	start, err := cli.ResolveStartPath(cli.Flags.Workspace)
	if err != nil {
		return readyResultForCLI{}, err
	}
	projectID, err := cli.ResolveProjectID(ctx, baseURL, start)
	if err != nil {
		return readyResultForCLI{}, err
	}
	response, callErr := apiClient.ReadyIssuesWithResponse(ctx, &generated.ReadyIssuesRequestOptions{
		PathParams: &generated.ReadyIssuesPath{ProjectID: projectID}, Query: params,
	})
	if response == nil {
		return readyResultForCLI{}, cli.ExternalCLITransportError(response, callErr)
	}
	if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return readyResultForCLI{}, err
	}
	return decodeReadyResult(response.Body)
}

func decodeReadyResult(body []byte) (readyResultForCLI, error) {
	var envelope struct {
		Issues []jsontext.Value `json:"issues"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return readyResultForCLI{}, err
	}

	result := readyResultForCLI{
		Raw:    jsontext.Value(body),
		Issues: make([]readyIssueForCLI, 0, len(envelope.Issues)),
	}
	for _, raw := range envelope.Issues {
		var issue readyIssueForCLI
		if err := json.Unmarshal(raw, &issue); err != nil {
			return readyResultForCLI{}, err
		}
		issue.Raw = raw
		result.Issues = append(result.Issues, issue)
	}
	return result, nil
}

func selectNextReadyIssue(candidates []readyIssueForCLI) (readyIssueForCLI, bool) {
	if len(candidates) == 0 {
		return readyIssueForCLI{}, false
	}

	selected := candidates[0]
	for _, candidate := range candidates[1:] {
		switch {
		case selected.Priority == nil && candidate.Priority != nil:
			selected = candidate
		case selected.Priority != nil && candidate.Priority != nil && *candidate.Priority < *selected.Priority:
			selected = candidate
		}
	}
	return selected, true
}
