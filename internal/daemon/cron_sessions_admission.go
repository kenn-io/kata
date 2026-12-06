package daemon

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"time"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federationcoord"
	"go.kenn.io/kata/pkg/client/generated"
)

// admitCronSessions holds the federation admission until the local write ends.
func admitCronSessions(ctx context.Context, cfg ServerConfig, projectID int64) (func(), error) {
	release, err := federationcoord.TryBeginSync(ctx, federationcoord.Key(cfg.DB.InstanceUID(), projectID), cfg.DB, projectID)
	if err != nil {
		return nil, cronForwardUnavailable("federation endpoint is busy; retry shortly")
	}
	fail := func(err error) (func(), error) { release(); return nil, err }
	binding, err := cfg.DB.FederationBindingByProject(ctx, projectID)
	if errors.Is(err, db.ErrNotFound) || (err == nil && binding.Role != db.FederationRoleSpoke) {
		return release, nil
	}
	if err != nil {
		return fail(cronForwardUnavailable("federation binding is unavailable"))
	}
	if !binding.Enabled || !binding.PushEnabled || binding.RelayConfig != nil {
		return fail(api.NewError(409, "federated_read_only", "run sessions cannot be recorded on this spoke: its federation binding is disabled, has push turned off, or uses a relay, so Kata cannot confirm the hub supports them", "Record the run without sessions, or run the command against the project's owning hub.", nil))
	}
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_, _, client, bindingOrigin, err := cronFederationTransport(probeCtx, cfg, projectID, binding)
	if err != nil {
		return fail(err)
	}
	metadata, features, err := readFederationHubMetadata(probeCtx, client, bindingOrigin, binding.HubProjectID)
	if errors.Is(err, ErrFederationReplicaHubUnavailable) {
		return fail(cronForwardUnavailable("hub metadata is unavailable"))
	}
	if err != nil {
		return fail(federationReplicaAPIError(err))
	}
	if metadata.ProjectID != binding.HubProjectID || metadata.ProjectUID != binding.HubProjectUID {
		return fail(federationReplicaAPIError(federationReplicaError(ErrFederationReplicaBindingConflict, "hub metadata identifies a different federation project", "use federation leave and join to repair the project binding")))
	}
	if err := db.RequireEventFeatures(features, db.CronRunSessionsEventFeature); err != nil {
		return fail(federationFeatureError(err))
	}
	current, err := cfg.DB.FederationBindingByProject(ctx, projectID)
	if err != nil || !current.Enabled || !current.PushEnabled || current.Role != binding.Role || current.RelayConfig != nil || current.HubURL != binding.HubURL || current.HubProjectID != binding.HubProjectID || current.HubProjectUID != binding.HubProjectUID || current.AllowInsecure != binding.AllowInsecure {
		return fail(cronForwardUnavailable("federation binding changed; retry with fresh credentials"))
	}
	return release, nil
}

var errFederationReplicaSigningRequired = errors.New("hub requires signed federation requests")

// readFederationHubMetadata bounds and decodes metadata without exposing hub
// response bodies in errors. The caller configures the credential and redirects.
func readFederationHubMetadata(ctx context.Context, client *http.Client, hubURL string, hubProjectID int64) (api.ProjectFederationBody, string, error) {
	apiClient, err := generated.NewDefaultClient(hubURL, runtime.WithHTTPClient(boundedProbeDoer{client: client, limit: federationRebindResponseLimit}))
	if err != nil {
		return api.ProjectFederationBody{}, "", federationReplicaError(ErrFederationReplicaInvalidInput, "build hub metadata request", "")
	}
	features := db.SupportedEventFeatures
	result, callErr := apiClient.GetFederationProjectMetadataWithResponse(ctx, &generated.GetFederationProjectMetadataRequestOptions{PathParams: &generated.GetFederationProjectMetadataPath{ProjectID: hubProjectID}, Header: &generated.GetFederationProjectMetadataHeaders{XKataEventFeatures: &features}})
	if busy := forwardedHubBusy(callErr); busy != nil {
		return api.ProjectFederationBody{}, "", busy
	}
	if result == nil {
		return api.ProjectFederationBody{}, "", federationReplicaError(ErrFederationReplicaHubUnavailable, "hub metadata request failed", "check the hub endpoint and retry")
	}
	response := result.HTTPResponse
	if response.StatusCode == http.StatusPreconditionRequired {
		return api.ProjectFederationBody{}, "", errors.Join(
			errFederationReplicaSigningRequired,
			federationReplicaError(
				ErrFederationReplicaCredentialConflict,
				"hub requires signed federation requests",
				"configure federation request signing for this project and retry",
			),
		)
	}
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return api.ProjectFederationBody{}, "", federationReplicaError(
			ErrFederationReplicaCredentialConflict,
			"hub rejected the federation enrollment",
			"check the hub and enrollment credentials",
		)
	}
	if response.StatusCode == http.StatusNotFound {
		return api.ProjectFederationBody{}, "", federationReplicaError(
			ErrFederationReplicaBindingConflict,
			"hub does not contain the federation project",
			"check the hub and project",
		)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return api.ProjectFederationBody{}, "", federationReplicaError(
			ErrFederationReplicaHubUnavailable,
			"hub metadata request returned an error",
			"check the hub endpoint and retry",
		)
	}
	var metadata api.ProjectFederationBody
	if err := json.Unmarshal(result.Body, &metadata); err != nil {
		return api.ProjectFederationBody{}, "", federationReplicaError(
			ErrFederationReplicaHubUnavailable,
			"hub returned invalid federation metadata",
			"check the hub endpoint and retry",
		)
	}
	return metadata, response.Header.Get(db.EventFeaturesHeader), nil
}
