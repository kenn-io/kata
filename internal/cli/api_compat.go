package cli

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

// The first daemon API version with each feature that a command needs.
const (
	APIVersionEventTypeFilter           = "0.154.0"
	APIVersionCronValidate              = api.CronValidateAPIVersion
	APIVersionCronDelivery              = "0.119.0"
	APIVersionSearchStatus              = "0.20.0"
	APIVersionListSort                  = "0.21.0"
	APIVersionSearchAll                 = "0.157.0"
	APIVersionDiscoveryPagination       = "0.27.0"
	APIVersionMoveDryRun                = "0.23.0"
	APIVersionMoveSubtree               = "0.35.0"
	APIVersionCloseTranscript           = "0.26.0"
	APIVersionTranscriptSelection       = "0.52.0"
	APIVersionOtherAgentCloseTranscript = "0.34.0"
	APIVersionDocbankAttachmentLink     = "0.38.0"
	APIVersionDocbankAttachmentReuse    = "0.47.0"
	APIVersionDocbankKeyHealth          = "0.44.0"
	APIVersionDocbankProbe              = "0.54.0"
	APIVersionFederationProjectLookup   = "0.49.0"
	APIVersionEffectiveCloseEventUID    = "0.40.0"
	APIVersionFileEvidence              = "0.127.0"
	APIVersionInitNameFromRemote        = "0.129.0"
	APIVersionInitNameFromLocalPath     = "0.133.0"
	APIVersionCommentLinks              = "0.28.0"
	APIVersionNotifyGuards              = api.NotifyGuardsAPIVersion
	APIVersionNotifyFollowUp            = "0.120.0"
	APIVersionLookalikeOptions          = api.LookalikeOptionsAPIVersion
	APIVersionReadyAndSearchFilters     = "0.8.0"
	APIVersionReadyPrioritySort         = "0.41.0"
	APIVersionGlobalListFilters         = "0.9.0"
	APIVersionDeleteReason              = "0.73.0"
	APIVersionCronHistory               = "0.86.0"
	APIVersionCronAccess                = "0.128.0"
	APIVersionCronRunStatusFilter       = cron.APIVersionRunStatusFilter
	APIVersionCronReap                  = "0.108.0"
	APIVersionHeldWorkflowUIDs          = api.CronHeldWorkflowsAPIVersion
	APIVersionReadOnlyTokens            = "0.151.0"
	// Inbox watch requires compact issue rows and complete cursor pagination.
	APIVersionInboxWatch = "0.43.0"
	// APIVersionMCPServer is the oldest daemon the native MCP server can
	// drive: it pins relationship targets with to_project_uid and
	// expected_project_uids and pages audit rows by event_id.
	APIVersionMCPServer = "0.11.0"
	// Fixed MCP scopes require the daemon to enforce X-Kata-Project-Scope
	// inside the request transaction before following historical issue refs.
	APIVersionMCPProjectScope = "0.35.0"
)

// DaemonAPIHealth is the part of the health response that version checks use.
type DaemonAPIHealth struct {
	APISchemaVersion string `json:"api_schema_version"`
	IdleShutdown     *struct {
		Timeout string `json:"timeout"`
	} `json:"idle_shutdown,omitempty"`
}

// RequireDaemonAPIVersion fails closed before a request that uses query
// parameters older daemons silently ignored. The health endpoint predates the
// filtered global queries, so it is safe to use as the capability handshake.
func RequireDaemonAPIVersion(
	ctx context.Context,
	client *http.Client,
	baseURL, required, feature string,
) error {
	_, err := RequireDaemonAPIVersionHealth(ctx, client, baseURL, required, feature)
	return err
}

// RequireDaemonAPIVersionHealth is RequireDaemonAPIVersion, and returns the
// health response it read.
func RequireDaemonAPIVersionHealth(
	ctx context.Context,
	client *http.Client,
	baseURL, required, feature string,
) (DaemonAPIHealth, error) {
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return DaemonAPIHealth{}, err
	}
	resp, callErr := apiClient.HealthWithResponse(ctx)
	if resp == nil {
		return DaemonAPIHealth{}, ExternalCLITransportError(resp, callErr)
	}
	if err := ExternalCLIResponseError(resp.StatusCode, resp.Body, callErr); err != nil {
		return DaemonAPIHealth{}, err
	}
	body := resp.Body
	var health DaemonAPIHealth
	if err := json.Unmarshal(body, &health); err != nil {
		return DaemonAPIHealth{}, fmt.Errorf("decode daemon API version: %w", err)
	}
	reported := strings.TrimSpace(health.APISchemaVersion)
	compatible, valid := APIVersionAtLeast(reported, required)
	if valid && compatible {
		return health, nil
	}
	return DaemonAPIHealth{}, &Error{
		Message:  DaemonAPITooOldMessage(feature, required, reported),
		Kind:     KindValidation,
		Code:     "daemon_api_too_old",
		ExitCode: ExitValidation,
	}
}

// DaemonAPITooOldMessage tells the user a daemon's API predates feature.
func DaemonAPITooOldMessage(feature, required, reported string) string {
	if reported = textsafe.Line(strings.TrimSpace(reported)); reported == "" {
		reported = "no api_schema_version"
	}
	return fmt.Sprintf("%s requires daemon API %s or newer; this daemon reports %s; upgrade the daemon", feature, required, reported)
}

// APIVersionAtLeast compares two API versions. valid is false when either one
// does not parse.
func APIVersionAtLeast(reported, required string) (atLeast, valid bool) {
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
