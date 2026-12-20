package main

import (
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func issueSyncLabel(provider string) string {
	switch provider {
	case "github":
		return "GitHub"
	case "notion":
		return "Notion"
	case "twenty":
		return "Twenty"
	case "todoist":
		return "Todoist"
	case "plane":
		return "Plane"
	case "linear":
		return "Linear"
	case "ticktick":
		return "TickTick"
	case "gitlab":
		return "GitLab"
	default:
		return provider
	}
}

// issueSyncIntervalFlag accepts a duration or whole seconds, at least one second.
func issueSyncIntervalFlag(provider, value string) (string, error) {
	value = strings.TrimSpace(value)
	seconds, err := strconv.Atoi(value)
	if err == nil && seconds >= 1 {
		return value, nil
	}
	if err != nil {
		duration, parseErr := time.ParseDuration(value)
		if parseErr == nil && duration >= time.Second {
			return value, nil
		}
	}
	return "", &cliError{Message: issueSyncLabel(provider) + " sync interval must be at least one second", Kind: kindValidation, ExitCode: ExitValidation}
}

// issueSyncSource holds the flags that pick one source of a provider, or, on
// enable, add another one.
type issueSyncSource struct {
	key       string
	addSource bool
}

func (s *issueSyncSource) register(cmd *cobra.Command, enable bool) {
	cmd.Flags().StringArray("source-key", nil, "select one source by the source key status prints; required when the project has several sources of this provider")
	if enable {
		cmd.Flags().BoolVar(&s.addSource, "add-source", false, "bind this source as another source of the provider instead of updating the existing one")
	}
}

// check validates the flags. When one is set it requires a daemon that
// honors it: older daemons ignore unknown query parameters and would act on
// their only source.
func (s *issueSyncSource) check(cmd *cobra.Command, a daemonAPI) error {
	if cmd.Flags().Changed("source-key") {
		keys, err := cmd.Flags().GetStringArray("source-key")
		if err != nil {
			return err
		}
		if len(keys) != 1 || strings.TrimSpace(keys[0]) == "" {
			return &cliError{Message: "--source-key must be specified once and cannot be empty", Kind: kindValidation, ExitCode: ExitValidation}
		}
		s.key = keys[0]
	}
	if s.key != "" && s.addSource {
		return &cliError{Message: "--add-source cannot be combined with --source-key", Kind: kindValidation, ExitCode: ExitValidation}
	}
	if s.key == "" && !s.addSource {
		return nil
	}
	feature := "--source-key"
	if s.addSource {
		feature = "--add-source"
	}
	return requireDaemonAPIVersion(a.ctx, a.client, a.baseURL, apiVersionIssueSyncSources, feature)
}

func (s *issueSyncSource) selector() *string {
	if s.key == "" {
		return nil
	}
	return new(s.key)
}

func (s *issueSyncSource) enableQuery() *generated.EnableIssueSyncQuery {
	if s.key == "" && !s.addSource {
		return nil
	}
	query := &generated.EnableIssueSyncQuery{SourceKey: s.selector()}
	if s.addSource {
		query.AddSource = new(true)
	}
	return query
}

func newIssueSyncDisableCmd(provider string) *cobra.Command {
	var source issueSyncSource
	cmd := &cobra.Command{
		Use:     "disable",
		Short:   "disable " + issueSyncLabel(provider) + " polling and retain imported issues",
		Long:    "Stop " + issueSyncLabel(provider) + " polling for this project. Imported issues stay.",
		Example: "  kata sync " + provider + " disable --agent",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, projectID, err := githubSyncProjectAPI(cmd, true)
			if err != nil {
				return err
			}
			if err := source.check(cmd, a); err != nil {
				return err
			}
			client, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
			if err != nil {
				return err
			}
			response, callErr := client.DisableIssueSyncWithResponse(a.ctx, &generated.DisableIssueSyncRequestOptions{PathParams: &generated.DisableIssueSyncPath{ProjectID: projectID, Provider: provider}, Query: disableQuery(&source), Body: &generated.DisableIssueSyncBody{}})
			if err := externalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			return issueSyncPrintBinding(cmd.OutOrStdout(), response.Body, provider, "disabled")
		},
	}
	source.register(cmd, false)
	return cmd
}

func newIssueSyncStatusCmd(provider string) *cobra.Command {
	var source issueSyncSource
	cmd := &cobra.Command{
		Use:     "status",
		Short:   "show " + issueSyncLabel(provider) + " source and sync progress",
		Long:    "Show the bound " + issueSyncLabel(provider) + " source and sync progress for this project. With several " + issueSyncLabel(provider) + " sources, pass --source-key to pick one.",
		Example: "  kata sync " + provider + " status --agent",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, projectID, err := githubSyncProjectAPI(cmd, false)
			if err != nil {
				return err
			}
			if err := source.check(cmd, a); err != nil {
				return err
			}
			client, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
			if err != nil {
				return err
			}
			response, callErr := client.GetIssueSyncStatusWithResponse(a.ctx, &generated.GetIssueSyncStatusRequestOptions{PathParams: &generated.GetIssueSyncStatusPath{ProjectID: projectID, Provider: provider}, Query: statusQuery(&source)})
			if err := externalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			return issueSyncPrintBinding(cmd.OutOrStdout(), response.Body, provider, "status")
		},
	}
	source.register(cmd, false)
	return cmd
}

func newIssueSyncOnceCmd(provider string) *cobra.Command {
	var source issueSyncSource
	cmd := &cobra.Command{
		Use:     "once",
		Short:   "run one daemon-side " + issueSyncLabel(provider) + " sync now",
		Long:    "Run one " + issueSyncLabel(provider) + " sync pass now instead of waiting for the poll interval.",
		Example: "  kata sync " + provider + " once --agent",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, projectID, err := githubSyncProjectAPI(cmd, true)
			if err != nil {
				return err
			}
			if err := source.check(cmd, a); err != nil {
				return err
			}
			a.client, err = longRunningClientForResolved(cmd.Context(), a.resolved)
			if err != nil {
				return err
			}
			client, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
			if err != nil {
				return err
			}
			response, callErr := client.RunIssueSyncOnceWithResponse(a.ctx, &generated.RunIssueSyncOnceRequestOptions{PathParams: &generated.RunIssueSyncOncePath{ProjectID: projectID, Provider: provider}, Query: onceQuery(&source), Body: &generated.RunIssueSyncOnceBody{}})
			if err := externalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			return issueSyncPrintOnce(cmd.OutOrStdout(), response.Body, provider)
		},
	}
	source.register(cmd, false)
	return cmd
}

func disableQuery(s *issueSyncSource) *generated.DisableIssueSyncQuery {
	if s.key == "" {
		return nil
	}
	return &generated.DisableIssueSyncQuery{SourceKey: s.selector()}
}

func statusQuery(s *issueSyncSource) *generated.GetIssueSyncStatusQuery {
	if s.key == "" {
		return nil
	}
	return &generated.GetIssueSyncStatusQuery{SourceKey: s.selector()}
}

func onceQuery(s *issueSyncSource) *generated.RunIssueSyncOnceQuery {
	if s.key == "" {
		return nil
	}
	return &generated.RunIssueSyncOnceQuery{SourceKey: s.selector()}
}
