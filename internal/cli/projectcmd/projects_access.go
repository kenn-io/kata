package projectcmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func projectsAccessCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "access",
		Short: "manage project team visibility",
		Long:  "Control which teams can see a project. Needs the daemon owner's authority.",
	}
	cmd.AddCommand(projectsAccessActionCmd(false), projectsAccessActionCmd(true))
	return cmd
}

func projectsAccessActionCmd(write bool) *cobra.Command {
	action := "show"
	if write {
		action = "set"
	}
	var visibility string
	var teamNames []string
	long := "Show the project's visibility (all or teams) and the teams that can see it."
	example := "  kata projects access show example-project --agent"
	if write {
		long = "Set who can see the project: --visibility all, or --visibility teams with one\n--team per team (name or UID). --visibility teams with no --team denies\nordinary access. Fails with conflict (exit 5) if another administrator\nchanged the policy in the meantime; re-read with access show and retry."
		example = "  kata projects access set example-project --visibility teams --team reviewers --agent\n  kata projects access set example-project --visibility all --agent"
	}
	cmd := &cobra.Command{Use: action + " <project>", Short: action + " project visibility", Long: long, Example: example, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if write && (visibility != "all" && visibility != "teams") {
			return &cli.Error{Message: "--visibility must be all or teams", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
		}
		if write && visibility == "all" && len(teamNames) > 0 {
			return &cli.Error{Message: "all visibility cannot contain teams", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
		}
		a, err := cli.DialDaemon(cmd.Context())
		if err != nil {
			return err
		}
		project, err := cli.ResolveProjectSelector(a, args[0])
		if err != nil {
			return err
		}
		client, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
		if err != nil {
			return err
		}
		current, callErr := client.GetProjectAccessWithResponse(a.Ctx, &generated.GetProjectAccessRequestOptions{PathParams: &generated.GetProjectAccessPath{ProjectID: project.ID}})
		if err := cli.ExternalCLITransportError(current, callErr); err != nil {
			return err
		}
		if err := cli.ExternalCLIResponseError(current.StatusCode, current.Body, callErr); err != nil {
			return err
		}
		if current.JSON200 == nil {
			return fmt.Errorf("daemon returned no access policy")
		}
		body := current.Body
		policy := current.JSON200.Policy
		if write {
			teams, err := cli.ResolveInitialTeamUIDs(a.Ctx, client, teamNames)
			if err != nil {
				return err
			}
			wire, callErr := client.SetProjectAccessWithResponse(a.Ctx, &generated.SetProjectAccessRequestOptions{PathParams: &generated.SetProjectAccessPath{ProjectID: project.ID}, Body: &generated.SetProjectAccessBody{Visibility: generated.SetProjectAccessRequestBodyVisibility(visibility), TeamUids: teams, Revision: &policy.Revision}})
			if err := cli.ExternalCLITransportError(wire, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(wire.StatusCode, wire.Body, callErr); err != nil {
				return err
			}
			if wire.JSON200 == nil {
				return fmt.Errorf("daemon returned no access policy")
			}
			body = wire.Body
			policy = wire.JSON200.Policy
		}
		_, emitted, err := cli.EmitPassthrough(cmd, body)
		if err != nil || emitted {
			return err
		}
		if cli.CurrentOutputMode() == cli.OutputAgent {
			return cli.WriteAgentOKLine(cmd.OutOrStdout(), "projects-access", cli.AgentRowField("project", project.Name), cli.AgentRowField("visibility", policy.Visibility), cli.AgentRowField("revision", fmt.Sprint(policy.Revision)), cli.AgentRowListField("teams", policy.TeamUids))
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "project=%s visibility=%s revision=%d teams=%s\n", textsafe.Line(project.Name), policy.Visibility, policy.Revision, strings.Join(policy.TeamUids, ","))
		return err
	}}
	if write {
		cmd.Flags().StringVar(&visibility, "visibility", "", "all or teams")
		cmd.Flags().StringArrayVar(&teamNames, "team", nil, "team name or UID (repeatable)")
	}
	return cmd
}
