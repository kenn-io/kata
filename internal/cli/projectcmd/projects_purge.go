package projectcmd

import (
	"bytes"
	"encoding/json/jsontext"
	"fmt"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// projectsPurgeCmd permanently deletes an archived project and frees its name.
// Gated by --force plus an X-Kata-Confirm header whose value is the exact
// string "PURGE <project>", mirroring `kata purge` for issues.
func projectsPurgeCmd() *cobra.Command {
	var force bool
	var confirm string
	var reason string
	cmd := &cobra.Command{
		Use:   "purge <project>",
		Short: "permanently delete an archived project (irreversible; frees the name)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !force {
				return &cli.Error{
					Message:  "purge requires --force; this is irreversible",
					Code:     "validation",
					Kind:     cli.KindValidation,
					ExitCode: cli.ExitValidation,
				}
			}
			ctx := cmd.Context()
			a, err := cli.DialDaemon(ctx)
			if err != nil {
				return err
			}
			project, err := cli.ResolveProjectSelectorIncludingArchived(a, args[0])
			if err != nil {
				return err
			}
			expected := fmt.Sprintf("PURGE %s", project.Name)
			confirm, err = cli.ResolveConfirm(cmd, confirm, expected,
				fmt.Sprintf("Type %q to confirm: ", expected))
			if err != nil {
				return err
			}
			actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
			purgeClient, err := cli.LongRunningClientForResolved(cmd.Context(), a.Resolved)
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, purgeClient)
			if err != nil {
				return err
			}
			body := &generated.PurgeProjectBody{Actor: actor}
			if reason != "" {
				body.Reason = &reason
			}
			response, callErr := apiClient.PurgeProjectWithResponse(ctx, &generated.PurgeProjectRequestOptions{
				PathParams: &generated.PurgeProjectPath{ProjectID: project.ID}, Body: body,
				Header: &generated.PurgeProjectHeaders{XKataConfirm: &confirm},
			})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs := response.Body
			return printProjectPurge(cmd, project.Name, bs)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "required to perform the purge")
	cmd.Flags().StringVar(&confirm, "confirm", "", `exact confirmation string ("PURGE <project>")`)
	cmd.Flags().StringVar(&reason, "reason", "", "free-text reason recorded in the audit tombstone")
	return cmd
}

func printProjectPurge(cmd *cobra.Command, name string, bs []byte) error {
	mode := cli.CurrentOutputMode()
	if mode == cli.OutputJSON {
		var buf bytes.Buffer
		if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	if mode == cli.OutputAgent {
		return cli.WriteAgentProjectAction(cmd.OutOrStdout(), "purge",
			cli.AgentRowField("project", name),
		)
	}
	if cli.Flags.Quiet {
		return nil
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(),
		"%s purged (irreversible); name is now free\n", textsafe.Line(name))
	return err
}
