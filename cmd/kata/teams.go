package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newTeamsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "teams",
		Short: "manage project-access teams",
		Long:  "Teams decide which canonical actors can see which projects (see kata projects access). Needs the daemon owner's authority. Team arguments take a name or UID.",
	}
	cmd.AddCommand(teamsCreateCmd(), teamsListCmd(), teamsShowCmd())
	members := &cobra.Command{Use: "members", Short: "manage canonical actor membership"}
	members.AddCommand(teamsMembershipCmd(true), teamsMembershipCmd(false))
	cmd.AddCommand(members)
	return cmd
}

func teamsCreateCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "create <name>",
		Short:   "create a project-access team",
		Long:    "Create a team. Add members with teams members add, then grant it projects with projects access set.",
		Example: "  kata teams create reviewers --agent",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := dialDaemon(cmd.Context())
			if err != nil {
				return err
			}
			client, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
			if err != nil {
				return err
			}
			wire, callErr := client.CreateTeamWithResponse(a.ctx, &generated.CreateTeamRequestOptions{Body: &generated.CreateTeamBody{Name: args[0]}})
			if err := externalCLITransportError(wire, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(wire.StatusCode, wire.Body, callErr); err != nil {
				return err
			}
			_, emitted, err := emitPassthrough(cmd, wire.Body)
			if err != nil || emitted {
				return err
			}
			if wire.JSON200 == nil {
				return fmt.Errorf("daemon returned no team")
			}
			team := wire.JSON200.Team
			if currentOutputMode() == outputAgent {
				return writeAgentOKLine(cmd.OutOrStdout(), "teams-create", agentRowField("team", team.Name), agentRowField("uid", team.UID))
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "created team %s uid=%s\n", textsafe.Line(team.Name), team.UID)
			return err
		},
	}
}

func teamsListCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Short:   "list project-access teams",
		Long:    "List the project-access teams on this daemon.",
		Example: "  kata teams list --agent",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := dialDaemon(cmd.Context())
			if err != nil {
				return err
			}
			client, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
			if err != nil {
				return err
			}
			wire, callErr := client.ListTeamsWithResponse(a.ctx)
			if err := externalCLITransportError(wire, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(wire.StatusCode, wire.Body, callErr); err != nil {
				return err
			}
			_, emitted, err := emitPassthrough(cmd, wire.Body)
			if err != nil || emitted {
				return err
			}
			if wire.JSON200 == nil {
				return fmt.Errorf("daemon returned no team list")
			}
			agent := currentOutputMode() == outputAgent
			if agent {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "OK teams count=%d\n", len(wire.JSON200.Teams)); err != nil {
					return err
				}
			}
			for _, team := range wire.JSON200.Teams {
				if agent {
					if err := writeAgentKVRow(cmd.OutOrStdout(), agentRowField("team", team.Name), agentRowField("uid", team.UID), agentRowField("revision", fmt.Sprint(team.Revision))); err != nil {
						return err
					}
					continue
				}
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s uid=%s revision=%d\n", textsafe.Line(team.Name), team.UID, team.Revision); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func teamsShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "show <team>",
		Short:   "show one team and its members",
		Long:    "Show one team and its members.",
		Example: "  kata teams show reviewers --agent",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := dialDaemon(cmd.Context())
			if err != nil {
				return err
			}
			client, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
			if err != nil {
				return err
			}
			uid, err := resolveTeamUID(a.ctx, client, args[0])
			if err != nil {
				return err
			}
			wire, callErr := client.ShowTeamWithResponse(a.ctx, &generated.ShowTeamRequestOptions{PathParams: &generated.ShowTeamPath{TeamUID: uid}})
			if err := externalCLITransportError(wire, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(wire.StatusCode, wire.Body, callErr); err != nil {
				return err
			}
			_, emitted, err := emitPassthrough(cmd, wire.Body)
			if err != nil || emitted {
				return err
			}
			if wire.JSON200 == nil {
				return fmt.Errorf("daemon returned no team")
			}
			if currentOutputMode() == outputAgent {
				return writeAgentOKLine(cmd.OutOrStdout(), "teams-show", agentRowField("team", wire.JSON200.Team.Name), agentRowField("uid", uid), agentRowField("revision", fmt.Sprint(wire.JSON200.Team.Revision)), agentRowListField("members", wire.JSON200.Members))
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "team %s uid=%s revision=%d\n", textsafe.Line(wire.JSON200.Team.Name), uid, wire.JSON200.Team.Revision); err != nil {
				return err
			}
			for _, member := range wire.JSON200.Members {
				if _, err := fmt.Fprintln(cmd.OutOrStdout(), textsafe.Line(member)); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func teamsMembershipCmd(present bool) *cobra.Command {
	action := "remove"
	if present {
		action = "add"
	}
	var actor string
	long := "Remove a canonical account actor from a team."
	example := "  kata teams members remove reviewers --actor alice --agent"
	if present {
		long = "Add a canonical account actor to a team. tokens create --team does the same when issuing a token."
		example = "  kata teams members add reviewers --actor alice --agent"
	}
	cmd := &cobra.Command{Use: action + " <team> --actor <actor>", Short: action + " a canonical actor's team membership", Long: long, Example: example, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		actor = strings.TrimSpace(actor)
		if actor == "" {
			return &cliError{Message: "--actor is required", Kind: kindValidation, ExitCode: ExitValidation}
		}
		a, err := dialDaemon(cmd.Context())
		if err != nil {
			return err
		}
		client, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
		if err != nil {
			return err
		}
		uid, err := resolveTeamUID(a.ctx, client, args[0])
		if err != nil {
			return err
		}
		if present {
			wire, callErr := client.AddTeamMemberWithResponse(a.ctx, &generated.AddTeamMemberRequestOptions{PathParams: &generated.AddTeamMemberPath{TeamUID: uid, Actor: actor}})
			if err := externalCLITransportError(wire, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(wire.StatusCode, wire.Body, callErr); err != nil {
				return err
			}
			_, emitted, err := emitPassthrough(cmd, wire.Body)
			if err != nil || emitted {
				return err
			}
		} else {
			wire, callErr := client.RemoveTeamMemberWithResponse(a.ctx, &generated.RemoveTeamMemberRequestOptions{PathParams: &generated.RemoveTeamMemberPath{TeamUID: uid, Actor: actor}})
			if err := externalCLITransportError(wire, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(wire.StatusCode, wire.Body, callErr); err != nil {
				return err
			}
			_, emitted, err := emitPassthrough(cmd, wire.Body)
			if err != nil || emitted {
				return err
			}
		}
		if currentOutputMode() == outputAgent {
			return writeAgentOKLine(cmd.OutOrStdout(), "teams-members-"+action, agentRowField("team", uid), agentRowField("actor", actor))
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s team membership uid=%s actor=%s\n", action, uid, textsafe.Line(actor))
		return err
	}}
	cmd.Flags().StringVar(&actor, "actor", "", "canonical account actor")
	return cmd
}

// Names are resolved only through the selected daemon's owner-authorized list.
func resolveTeamUID(ctx context.Context, client *kataclient.Client, selector string) (string, error) {
	teams, err := listTeamsForResolution(ctx, client)
	if err != nil {
		return "", err
	}
	return matchTeamUID(teams, selector)
}

func listTeamsForResolution(ctx context.Context, client *kataclient.Client) ([]generated.Team, error) {
	wire, callErr := client.ListTeamsWithResponse(ctx)
	if wire == nil {
		return nil, externalCLITransportError(wire, callErr)
	}
	if err := externalCLIResponseError(wire.StatusCode, wire.Body, callErr); err != nil {
		return nil, err
	}
	if wire.JSON200 == nil {
		return nil, fmt.Errorf("daemon returned no team list")
	}
	return wire.JSON200.Teams, nil
}

func matchTeamUID(teams []generated.Team, selector string) (string, error) {
	selector = strings.TrimSpace(selector)
	resolved := ""
	for _, team := range teams {
		if team.Name == selector || team.UID == selector {
			if resolved != "" && resolved != team.UID {
				return "", &cliError{Message: "team selector is ambiguous; use its UID", Kind: kindConflict, ExitCode: ExitConflict}
			}
			resolved = team.UID
		}
	}
	if resolved == "" {
		return "", &cliError{Message: "team not found", Kind: kindNotFound, ExitCode: ExitNotFound}
	}
	return resolved, nil
}

func resolveInitialTeamUIDs(ctx context.Context, client *kataclient.Client, names []string) ([]string, error) {
	teams := make([]string, 0, len(names))
	if len(names) == 0 {
		return teams, nil
	}
	listed, err := listTeamsForResolution(ctx, client)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		uid, err := matchTeamUID(listed, name)
		if err != nil {
			return nil, err
		}
		teams = append(teams, uid)
	}
	return teams, nil
}
