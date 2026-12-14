package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/roamsync"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

const apiVersionRoamResearchSync = "0.131.0"

func newRoamResearchSyncCmd() *cobra.Command {
	const provider = roamsync.Provider
	cmd := &cobra.Command{
		Use: provider, Short: "send closes and reopens to linked Roam Research blocks",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	disable := newIssueSyncDisableCmd(provider)
	disable.Short = "pause delivery and retain links and pending changes"
	disable.Long = disable.Short
	cmd.AddCommand(newRoamResearchEnableCmd(), newRoamResearchLinkCmd(false), newRoamResearchLinkCmd(true), newIssueSyncStatusCmd(provider), newIssueSyncOnceCmd(provider), disable)
	return cmd
}

func newRoamResearchEnableCmd() *cobra.Command {
	var graph, transport, endpoint, mode, interval string
	cmd := &cobra.Command{Use: "enable", Short: "enable outbound sync to the daemon's configured Roam graph", Args: cobra.NoArgs}
	cmd.Flags().StringVar(&graph, "graph", "", "graph configured in [roam_research_sync]")
	cmd.Flags().StringVar(&transport, "transport", "", "daemon transport (local or mcp)")
	cmd.Flags().StringVar(&endpoint, "endpoint", "", "loopback HTTP endpoint configured on the daemon")
	cmd.Flags().StringVar(&mode, "status-sync", "", "status direction (outbound only)")
	cmd.Flags().StringVar(&interval, "interval", "", "poll duration or seconds (default 1m)")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		body := &generated.EnableIssueSyncBody{Config: map[string]any{}}
		if cmd.Flags().Changed("transport") && transport != "local" && transport != "mcp" {
			return &cliError{Message: "transport must be local or mcp", Kind: kindValidation, ExitCode: ExitValidation}
		}
		for key, value := range map[string]string{"graph": graph, "transport": transport, "endpoint": endpoint} {
			if cmd.Flags().Changed(key) {
				body.Config[key] = value
			}
		}
		if cmd.Flags().Changed("status-sync") {
			if mode != "outbound" {
				return &cliError{Message: "Roam Research supports only outbound status sync", Kind: kindValidation, ExitCode: ExitValidation}
			}
			body.StatusSync = new(generated.EnableIssueSyncRequestBodyStatusSync(mode))
		}
		if cmd.Flags().Changed("interval") {
			value, err := issueSyncIntervalFlag(roamsync.Provider, interval)
			if err != nil {
				return err
			}
			body.Interval = &value
		}
		a, pid, err := githubSyncProjectAPI(cmd, true)
		if err != nil {
			return err
		}
		if err := requireDaemonAPIVersion(a.ctx, a.client, a.baseURL, apiVersionRoamResearchSync, "Roam Research sync"); err != nil {
			return err
		}
		client, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
		if err != nil {
			return err
		}
		response, callErr := client.EnableIssueSyncWithResponse(a.ctx, &generated.EnableIssueSyncRequestOptions{PathParams: &generated.EnableIssueSyncPath{ProjectID: pid, Provider: roamsync.Provider}, Body: body})
		if err := externalCLITransportError(response, callErr); err != nil {
			return err
		}
		if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		return issueSyncPrintBinding(cmd.OutOrStdout(), response.Body, roamsync.Provider, "enabled")
	}
	return cmd
}

func newRoamResearchLinkCmd(unlink bool) *cobra.Command {
	cmd := &cobra.Command{Use: "link <issue-ref> <block-uid>", Short: "link an existing Roam block for future closes and reopens", Args: cobra.ExactArgs(2)}
	if unlink {
		cmd.Use = "unlink <issue-ref>"
		cmd.Short = "remove a Roam block link and discard its pending change"
		cmd.Args = cobra.ExactArgs(1)
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if !unlink {
			if err := roamsync.ValidateUID(args[1]); err != nil {
				return &cliError{Message: err.Error(), Kind: kindValidation, ExitCode: ExitValidation}
			}
		}
		ctx, base, pid, ref, err := resolveIssueRefForCommand(cmd, args[0])
		if err != nil {
			return err
		}
		hc, err := httpClientFor(ctx, base)
		if err != nil {
			return err
		}
		if err := requireDaemonAPIVersion(ctx, hc, base, apiVersionRoamResearchSync, "Roam Research sync"); err != nil {
			return err
		}
		client, err := kataclient.NewWithHTTPClient(base, hc)
		if err != nil {
			return err
		}
		actor, _ := resolveActor(ctx, flags.As, nil)
		var raw []byte
		if unlink {
			resp, callErr := client.UnlinkIssueStatusWithResponse(ctx, &generated.UnlinkIssueStatusRequestOptions{PathParams: &generated.UnlinkIssueStatusPath{ProjectID: pid, Provider: roamsync.Provider}, Body: &generated.UnlinkIssueStatusBody{IssueRef: ref.RefForAPI, Actor: &actor}})
			if err := externalCLITransportError(resp, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(resp.StatusCode, resp.Body, callErr); err != nil {
				return err
			}
			raw = resp.Body
		} else {
			resp, callErr := client.LinkIssueStatusWithResponse(ctx, &generated.LinkIssueStatusRequestOptions{PathParams: &generated.LinkIssueStatusPath{ProjectID: pid, Provider: roamsync.Provider}, Body: &generated.LinkIssueStatusBody{IssueRef: ref.RefForAPI, ExternalID: args[1], Actor: &actor}})
			if err := externalCLITransportError(resp, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(resp.StatusCode, resp.Body, callErr); err != nil {
				return err
			}
			raw = resp.Body
		}
		if currentOutputMode() == outputJSON {
			return emitJSON(cmd.OutOrStdout(), jsontext.Value(raw))
		}
		var out generated.IssueStatusLinkBody
		if err := json.Unmarshal(raw, &out); err != nil {
			return err
		}
		var hint string
		if !unlink {
			hint = " (block unchanged until the next close or reopen)"
			if currentOutputMode() == outputAgent {
				hint = " initial_sync=false"
			}
		}
		if currentOutputMode() == outputAgent {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "OK roam-research-sync result=%s issue_ref=%s external_id=%s%s\n", agentValue(out.Result), agentValue(out.IssueRef), agentValue(out.ExternalID), hint)
		} else {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s Roam block %s%s\n", textsafe.Line(out.IssueRef), textsafe.Line(out.Result), textsafe.Line(out.ExternalID), hint)
		}
		return err
	}
	return cmd
}
