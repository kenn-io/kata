package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
)

const (
	apiVersionEventTypeFilter           = "0.154.0"
	apiVersionCronValidate              = api.CronValidateAPIVersion
	apiVersionCronDelivery              = "0.119.0"
	apiVersionSearchStatus              = "0.20.0"
	apiVersionListSort                  = "0.21.0"
	apiVersionDiscoveryPagination       = "0.27.0"
	apiVersionMoveDryRun                = "0.23.0"
	apiVersionMoveSubtree               = "0.35.0"
	apiVersionCloseTranscript           = "0.26.0"
	apiVersionTranscriptSelection       = "0.52.0"
	apiVersionOtherAgentCloseTranscript = "0.34.0"
	apiVersionDocbankAttachmentLink     = "0.38.0"
	apiVersionDocbankAttachmentReuse    = "0.47.0"
	apiVersionDocbankKeyHealth          = "0.44.0"
	apiVersionDocbankProbe              = "0.54.0"
	apiVersionFederationProjectLookup   = "0.49.0"
	apiVersionEffectiveCloseEventUID    = "0.40.0"
	apiVersionFileEvidence              = "0.127.0"
	apiVersionInitNameFromRemote        = "0.129.0"
	apiVersionInitNameFromLocalPath     = "0.133.0"
	apiVersionCommentLinks              = "0.28.0"
	apiVersionNotifyGuards              = api.NotifyGuardsAPIVersion
	apiVersionNotifyFollowUp            = "0.120.0"
	apiVersionLookalikeOptions          = api.LookalikeOptionsAPIVersion
	apiVersionReadyAndSearchFilters     = "0.8.0"
	apiVersionReadyPrioritySort         = "0.41.0"
	apiVersionGlobalListFilters         = "0.9.0"
	apiVersionDeleteReason              = "0.73.0"
	apiVersionCronHistory               = "0.86.0"
	apiVersionCronAccess                = "0.128.0"
	apiVersionCronRunStatusFilter       = cron.APIVersionRunStatusFilter
	apiVersionCronReap                  = "0.108.0"
	apiVersionHeldWorkflowUIDs          = api.CronHeldWorkflowsAPIVersion
	apiVersionReadOnlyTokens            = "0.151.0"
	// Inbox watch requires compact issue rows and complete cursor pagination.
	apiVersionInboxWatch = "0.43.0"
	// apiVersionMCPServer is the oldest daemon the native MCP server can
	// drive: it pins relationship targets with to_project_uid and
	// expected_project_uids and pages audit rows by event_id.
	apiVersionMCPServer = "0.11.0"
	// Fixed MCP scopes require the daemon to enforce X-Kata-Project-Scope
	// inside the request transaction before following historical issue refs.
	apiVersionMCPProjectScope = "0.35.0"
)

type daemonAPIHealth struct {
	APISchemaVersion string `json:"api_schema_version"`
	IdleShutdown     *struct {
		Timeout string `json:"timeout"`
	} `json:"idle_shutdown,omitempty"`
}

// requireDaemonAPIVersion fails closed before a request that uses query
// parameters older daemons silently ignored. The health endpoint predates the
// filtered global queries, so it is safe to use as the capability handshake.
func requireDaemonAPIVersion(
	ctx context.Context,
	client *http.Client,
	baseURL, required, feature string,
) error {
	_, err := requireDaemonAPIVersionHealth(ctx, client, baseURL, required, feature)
	return err
}

func requireDaemonAPIVersionHealth(
	ctx context.Context,
	client *http.Client,
	baseURL, required, feature string,
) (daemonAPIHealth, error) {
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return daemonAPIHealth{}, err
	}
	resp, callErr := apiClient.HealthWithResponse(ctx)
	if resp == nil {
		return daemonAPIHealth{}, externalCLITransportError(resp, callErr)
	}
	if err := externalCLIResponseError(resp.StatusCode, resp.Body, callErr); err != nil {
		return daemonAPIHealth{}, err
	}
	body := resp.Body
	var health daemonAPIHealth
	if err := json.Unmarshal(body, &health); err != nil {
		return daemonAPIHealth{}, fmt.Errorf("decode daemon API version: %w", err)
	}
	reported := strings.TrimSpace(health.APISchemaVersion)
	compatible, valid := apiVersionAtLeast(reported, required)
	if valid && compatible {
		return health, nil
	}
	return daemonAPIHealth{}, &cliError{
		Message:  daemonAPITooOldMessage(feature, required, reported),
		Kind:     kindValidation,
		Code:     "daemon_api_too_old",
		ExitCode: ExitValidation,
	}
}

// daemonAPITooOldMessage tells the user a daemon's API predates feature.
func daemonAPITooOldMessage(feature, required, reported string) string {
	if reported = textsafe.Line(strings.TrimSpace(reported)); reported == "" {
		reported = "no api_schema_version"
	}
	return fmt.Sprintf("%s requires daemon API %s or newer; this daemon reports %s; upgrade the daemon", feature, required, reported)
}

func apiVersionAtLeast(reported, required string) (atLeast, valid bool) {
	reportedParts, ok := parseAPIVersion(reported)
	if !ok {
		return false, false
	}
	requiredParts, ok := parseAPIVersion(required)
	if !ok {
		return false, false
	}
	for i := range reportedParts {
		if reportedParts[i] != requiredParts[i] {
			return reportedParts[i] > requiredParts[i], true
		}
	}
	return true, true
}

func parseAPIVersion(value string) ([3]int, bool) {
	var out [3]int
	value = strings.TrimSpace(value)
	if suffix := strings.IndexAny(value, "-+"); suffix >= 0 {
		value = value[:suffix]
	}
	parts := strings.Split(value, ".")
	if len(parts) != len(out) {
		return out, false
	}
	for i, part := range parts {
		parsed, err := strconv.Atoi(part)
		if err != nil || parsed < 0 {
			return out, false
		}
		out[i] = parsed
	}
	return out, true
}
