package commands

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

type federationRebindCLIResult struct {
	Project   string `json:"project"`
	ProjectID int64  `json:"project_id"`
	OldOrigin string `json:"old_origin,omitempty"`
	NewOrigin string `json:"new_origin,omitempty"`
	State     string `json:"state"`
	Error     string `json:"error,omitempty"`
}

type federationRebindCLIOutput struct {
	Results []federationRebindCLIResult `json:"results"`
}

func federationRebindCmd() *cobra.Command {
	var hubCatalog string
	var all bool
	cmd := &cobra.Command{
		Use:   "rebind [project]",
		Short: "move spoke bindings to a configured HTTPS hub endpoint",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 && strings.TrimSpace(cli.Flags.Project) != "" {
				return federationRebindSelectorError("positional project and --project are mutually exclusive")
			}
			if all && (len(args) > 0 || strings.TrimSpace(cli.Flags.Project) != "") {
				return federationRebindSelectorError("--all and a single project selector are mutually exclusive")
			}
			ctx := cmd.Context()
			a, err := cli.DialDaemonForHub(ctx)
			if err != nil {
				return err
			}
			targets, err := federationRebindTargets(cmd, a, args, all)
			if err != nil {
				return err
			}
			results := make([]federationRebindCLIResult, 0, len(targets))
			failed := 0
			for _, target := range targets {
				result, rebindErr := executeFederationRebind(a, target, hubCatalog)
				if rebindErr != nil {
					if !all {
						return rebindErr
					}
					failed++
					result = federationRebindCLIResult{
						Project: target.ProjectName, ProjectID: target.ProjectID,
						State: "failed", Error: textsafe.Line(rebindErr.Error()),
					}
				}
				results = append(results, result)
			}
			if err := printFederationRebind(cmd, results, failed); err != nil {
				return err
			}
			if failed > 0 {
				return &cli.Error{
					Message: fmt.Sprintf("%d of %d federation rebind operations failed", failed, len(results)),
					Code:    "federation_rebind_partial_failure", Kind: cli.KindConflict, ExitCode: cli.ExitConflict,
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&hubCatalog, "hub", "", "named daemon catalog entry containing the replacement HTTPS hub URL")
	cmd.Flags().BoolVar(&all, "all", false, "rebind every local spoke independently")
	if err := cmd.MarkFlagRequired("hub"); err != nil {
		panic(err)
	}
	return cmd
}

func federationRebindSelectorError(message string) error {
	return &cli.Error{Message: message, Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
}

func federationRebindTargets(
	cmd *cobra.Command,
	a cli.DaemonAPI,
	args []string,
	all bool,
) ([]api.FederationProjectStatus, error) {
	// Archived projects can retain live spoke bindings, so endpoint migrations
	// must discover them for both explicit selectors and --all.
	var federationStatus api.FederationStatusBody
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return nil, err
	}
	callResp, callErr := apiClient.GetFederationStatusWithResponse(a.Ctx, &generated.GetFederationStatusRequestOptions{Query: &generated.GetFederationStatusQuery{Include: new("archived")}})
	if callResp == nil {
		return nil, cli.ExternalCLITransportError(callResp, callErr)
	}
	if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(callResp.Body, &federationStatus); err != nil {
		return nil, err
	}
	if all {
		targets := make([]api.FederationProjectStatus, 0, len(federationStatus.Statuses))
		for _, candidate := range federationStatus.Statuses {
			if candidate.Role == string(db.FederationRoleSpoke) {
				targets = append(targets, candidate)
			}
		}
		sort.Slice(targets, func(i, j int) bool { return targets[i].ProjectID < targets[j].ProjectID })
		return targets, nil
	}

	name := strings.TrimSpace(cli.Flags.Project)
	if len(args) > 0 {
		name = strings.TrimSpace(args[0])
	}
	if name != "" {
		for _, candidate := range federationStatus.Statuses {
			if candidate.ProjectName != name {
				continue
			}
			if candidate.Role != string(db.FederationRoleSpoke) {
				return nil, federationRebindNotSpoke(name)
			}
			return []api.FederationProjectStatus{candidate}, nil
		}
		return nil, federationRebindNotSpoke(name)
	}

	project, err := resolveFederationProject(cmd, a, nil, false, "")
	if err != nil {
		return nil, err
	}
	for _, candidate := range federationStatus.Statuses {
		if candidate.ProjectID != project.ID {
			continue
		}
		if candidate.Role != string(db.FederationRoleSpoke) {
			return nil, federationRebindNotSpoke(project.Name)
		}
		return []api.FederationProjectStatus{candidate}, nil
	}
	return nil, federationRebindNotSpoke(project.Name)
}

func federationRebindNotSpoke(project string) error {
	return &cli.Error{
		Message: fmt.Sprintf("project %s is not a federation spoke", textsafe.Line(project)),
		Code:    "not_a_spoke", Kind: cli.KindConflict, ExitCode: cli.ExitConflict,
	}
}

func executeFederationRebind(
	a cli.DaemonAPI,
	target api.FederationProjectStatus,
	hubCatalog string,
) (federationRebindCLIResult, error) {
	var response api.RebindFederationReplicaResponseBody
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return federationRebindCLIResult{}, err
	}
	body := &generated.RebindFederationReplicaBody{HubCatalog: strings.TrimSpace(hubCatalog)}
	callResp, callErr := apiClient.RebindFederationReplicaWithResponse(a.Ctx, &generated.RebindFederationReplicaRequestOptions{PathParams: &generated.RebindFederationReplicaPath{ProjectID: target.ProjectID}, Body: body})
	if callResp == nil {
		return federationRebindCLIResult{}, cli.ExternalCLITransportError(callResp, callErr)
	}
	if err := cli.ExternalCLIResponseError(callResp.StatusCode, callResp.Body, callErr); err != nil {
		return federationRebindCLIResult{}, err
	}
	if err := json.Unmarshal(callResp.Body, &response); err != nil {
		return federationRebindCLIResult{}, err
	}
	return federationRebindCLIResult{
		Project: response.Project.Name, ProjectID: response.Project.ID,
		OldOrigin: response.OldOrigin, NewOrigin: response.NewOrigin, State: response.State,
	}, nil
}

func printFederationRebind(cmd *cobra.Command, results []federationRebindCLIResult, failed int) error {
	switch cli.CurrentOutputMode() {
	case cli.OutputJSON:
		var output bytes.Buffer
		if err := cli.EmitJSON(&output, federationRebindCLIOutput{Results: results}); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), output.String())
		return err
	case cli.OutputAgent:
		if failed == 0 {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "OK federation-rebind count=%d failed=0\n", len(results)); err != nil {
				return err
			}
		}
		for _, result := range results {
			fields := []cli.AgentField{
				cli.AgentRowField("project", result.Project),
				cli.AgentRowField("project_id", strconv.FormatInt(result.ProjectID, 10)),
				cli.AgentRowField("state", result.State),
			}
			if result.OldOrigin != "" {
				fields = append(fields, cli.AgentRowField("old_origin", result.OldOrigin))
			}
			if result.NewOrigin != "" {
				fields = append(fields, cli.AgentRowField("new_origin", result.NewOrigin))
			}
			if result.Error != "" {
				fields = append(fields, cli.AgentRowField("error", result.Error))
			}
			if err := cli.WriteAgentKVRow(cmd.OutOrStdout(), fields...); err != nil {
				return err
			}
		}
		return nil
	default:
		if cli.Flags.Quiet {
			return nil
		}
		for _, result := range results {
			switch result.State {
			case "rebound":
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "rebound federation endpoint for %s: %s -> %s\n",
					textsafe.Line(result.Project), textsafe.Line(result.OldOrigin), textsafe.Line(result.NewOrigin)); err != nil {
					return err
				}
			case "resumed":
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "resumed federation endpoint rebind for %s: %s -> %s\n",
					textsafe.Line(result.Project), textsafe.Line(result.OldOrigin), textsafe.Line(result.NewOrigin)); err != nil {
					return err
				}
			case "unchanged":
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "federation endpoint already uses %s for %s\n",
					textsafe.Line(result.NewOrigin), textsafe.Line(result.Project)); err != nil {
					return err
				}
			default:
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "federation endpoint rebind failed for %s: %s\n",
					textsafe.Line(result.Project), textsafe.Line(result.Error)); err != nil {
					return err
				}
			}
		}
		return nil
	}
}
