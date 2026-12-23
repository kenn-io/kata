package daemon

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"time"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federationcoord"
	"go.kenn.io/kata/pkg/client/generated"
)

// admitCronSessions holds the federation admission until the local write ends.
// When requireSummaryV2 is also true, the same hub probe confirms
// cron_run_summary_v2 and binds the endpoint fence so the write commits without
// re-acquiring the sync lock.
func admitCronSessions(ctx context.Context, cfg httpd.Config, projectID int64, requireSummaryV2 bool) (context.Context, func(), error) {
	return admitCronSpokeFeature(
		ctx, cfg, projectID,
		db.CronRunSessionsEventFeature,
		"run sessions cannot be recorded on this spoke: its federation binding is disabled, has push turned off, or uses a relay, so Kata cannot confirm the hub supports them",
		"Record the run without sessions, or run the command against the project's owning hub.",
		requireSummaryV2,
	)
}

// admitCronWorkflowArgv holds federation admission for a workflow write that
// carries literal argv steps so a spoke never queues an argv event behind a
// hub that cannot ingest it.
func admitCronWorkflowArgv(ctx context.Context, cfg httpd.Config, projectID int64) (context.Context, func(), error) {
	return admitCronSpokeFeature(
		ctx, cfg, projectID,
		db.CronWorkflowArgvEventFeature,
		"argv workflows cannot be saved on this spoke: its federation binding is disabled, has push turned off, or uses a relay, so Kata cannot confirm the hub supports them",
		"Use command or prompt steps, or run the command against the project's owning hub.",
		false,
	)
}

func admitCronSpokeFeature(ctx context.Context, cfg httpd.Config, projectID int64, feature, readOnlyMsg, readOnlyHint string, requireSummaryV2 bool) (context.Context, func(), error) {
	release, err := federationcoord.TryBeginSync(ctx, federationcoord.Key(cfg.DB.InstanceUID(), projectID), cfg.DB, projectID)
	if err != nil {
		return ctx, nil, cronForwardUnavailable("federation endpoint is busy; retry shortly")
	}
	fail := func(err error) (context.Context, func(), error) { release(); return ctx, nil, err }
	binding, err := cfg.DB.FederationBindingByProject(ctx, projectID)
	if errors.Is(err, db.ErrNotFound) {
		ctx = db.WithCronSessionsBinding(ctx, nil)
		if requireSummaryV2 {
			ctx = db.WithCronSummaryBinding(ctx, nil)
		}
		return ctx, release, nil
	}
	if err == nil && binding.Role != db.FederationRoleSpoke {
		ctx = db.WithCronSessionsBinding(ctx, &binding)
		if requireSummaryV2 {
			ctx = db.WithCronSummaryBinding(ctx, &binding)
		}
		return ctx, release, nil
	}
	if err != nil {
		return fail(cronForwardUnavailable("federation binding is unavailable"))
	}
	if !binding.Enabled || !binding.PushEnabled || binding.RelayConfig != nil {
		return fail(api.NewError(409, "federated_read_only", readOnlyMsg, readOnlyHint, nil))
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
	if err := db.RequireEventFeatures(features, feature); err != nil {
		return fail(federationFeatureError(err))
	}
	if requireSummaryV2 {
		if err := db.RequireEventFeatures(features, db.CronRunSummaryV2Feature); err != nil {
			return fail(cronSummaryUnsupported())
		}
	}
	current, err := cfg.DB.FederationBindingByProject(ctx, projectID)
	if err != nil || !current.Enabled || !current.PushEnabled || current.Role != binding.Role || current.RelayConfig != nil || current.HubURL != binding.HubURL || current.HubProjectID != binding.HubProjectID || current.HubProjectUID != binding.HubProjectUID || current.AllowInsecure != binding.AllowInsecure {
		return fail(cronForwardUnavailable("federation binding changed; retry with fresh credentials"))
	}
	ctx = db.WithCronSessionsBinding(ctx, &current)
	if requireSummaryV2 {
		ctx = db.WithCronSummaryBinding(ctx, &current)
	}
	return ctx, release, nil
}

var errFederationReplicaSigningRequired = errors.New("hub requires signed federation requests")

// readFederationHubMetadata bounds and decodes metadata without exposing hub
// response bodies in errors. The caller configures the credential and redirects.
func readFederationHubMetadata(ctx context.Context, client *http.Client, hubURL string, hubProjectID int64) (api.ProjectFederationBody, string, error) {
	apiClient, err := generated.NewDefaultClient(hubURL, runtime.WithHTTPClient(httpd.BoundedProbeDoer{Client: client, Limit: federationRebindResponseLimit}))
	if err != nil {
		return api.ProjectFederationBody{}, "", federationReplicaError(ErrFederationReplicaInvalidInput, "build hub metadata request", "")
	}
	features := db.SupportedEventFeatures
	result, callErr := apiClient.GetFederationProjectMetadataWithResponse(ctx, &generated.GetFederationProjectMetadataRequestOptions{PathParams: &generated.GetFederationProjectMetadataPath{ProjectID: hubProjectID}, Header: &generated.GetFederationProjectMetadataHeaders{XKataEventFeatures: &features}})
	if busy := httpd.ForwardedHubBusy(callErr); busy != nil {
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
