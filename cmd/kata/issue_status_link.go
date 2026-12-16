package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newIssueSyncLinkCmd(provider string) *cobra.Command {
	var source issueSyncSource
	cmd := &cobra.Command{
		Use: "link <issue-ref> <remote-id>", Short: "link an existing issue to a remote status object", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, baseURL, projectID, ref, err := resolveIssueRefForCommand(cmd, args[0])
			if err != nil {
				return err
			}
			hc, err := longRunningClientFor(ctx, baseURL)
			if err != nil {
				return err
			}
			actor, _ := resolveActor(ctx, flags.As, nil)
			if err := source.check(cmd, daemonAPI{ctx: ctx, baseURL: baseURL, client: hc}); err != nil {
				return err
			}
			if err := requireDaemonAPIVersion(ctx, hc, baseURL, apiVersionIssueStatusLinks, "link"); err != nil {
				return err
			}
			a, err := kataclient.NewWithHTTPClient(baseURL, hc)
			if err != nil {
				return err
			}
			response, callErr := a.LinkIssueStatusWithResponse(ctx, &generated.LinkIssueStatusRequestOptions{PathParams: &generated.LinkIssueStatusPath{ProjectID: projectID, Provider: provider, Ref: ref.RefForAPI}, Query: linkQuery(&source), Body: &generated.LinkIssueStatusBody{Actor: &actor, RemoteID: args[1]}})
			if err := externalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			if currentOutputMode() == outputJSON {
				return emitJSON(cmd.OutOrStdout(), jsontext.Value(response.Body))
			}
			var body generated.LinkIssueStatusResponseBody
			if err := json.Unmarshal(response.Body, &body); err != nil {
				return err
			}
			if currentOutputMode() == outputAgent {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "OK %s-sync action=link external_id=%s status=%s source=%s\n", provider, agentValue(body.Mapping.ExternalID), agentValue(body.Mapping.Status), agentValue(body.Mapping.Source))
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s status link: %s (%s)\n", issueSyncLabel(provider), textsafe.Line(body.Mapping.ExternalID), textsafe.Line(body.Mapping.Status))
			return err
		},
	}
	source.register(cmd, false)
	return cmd
}

func newIssueSyncUnlinkCmd(provider string) *cobra.Command {
	var source issueSyncSource
	cmd := &cobra.Command{
		Use: "unlink <issue-ref>", Short: "remove an existing issue status link", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, baseURL, projectID, ref, err := resolveIssueRefForCommand(cmd, args[0])
			if err != nil {
				return err
			}
			hc, err := longRunningClientFor(ctx, baseURL)
			if err != nil {
				return err
			}
			actor, _ := resolveActor(ctx, flags.As, nil)
			if err := source.check(cmd, daemonAPI{ctx: ctx, baseURL: baseURL, client: hc}); err != nil {
				return err
			}
			if err := requireDaemonAPIVersion(ctx, hc, baseURL, apiVersionIssueStatusLinks, "unlink"); err != nil {
				return err
			}
			client, err := kataclient.NewWithHTTPClient(baseURL, hc)
			if err != nil {
				return err
			}
			response, callErr := client.UnlinkIssueStatusWithResponse(ctx, &generated.UnlinkIssueStatusRequestOptions{PathParams: &generated.UnlinkIssueStatusPath{ProjectID: projectID, Provider: provider, Ref: ref.RefForAPI}, Query: unlinkQuery(&source), Body: &generated.UnlinkIssueStatusBody{Actor: &actor}})
			if err := externalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			if currentOutputMode() == outputJSON {
				return emitJSON(cmd.OutOrStdout(), jsontext.Value(response.Body))
			}
			if currentOutputMode() == outputAgent {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "OK %s-sync action=unlink\n", provider)
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s status link removed\n", issueSyncLabel(provider))
			return err
		},
	}
	source.register(cmd, false)
	return cmd
}

func linkQuery(s *issueSyncSource) *generated.LinkIssueStatusQuery {
	if s.key == "" {
		return nil
	}
	return &generated.LinkIssueStatusQuery{SourceKey: s.selector()}
}
func unlinkQuery(s *issueSyncSource) *generated.UnlinkIssueStatusQuery {
	if s.key == "" {
		return nil
	}
	return &generated.UnlinkIssueStatusQuery{SourceKey: s.selector()}
}
