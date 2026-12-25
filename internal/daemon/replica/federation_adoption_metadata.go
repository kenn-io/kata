package replica

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/pkg/client/generated"
)

// ReadFederationHubMetadata bounds and decodes metadata without exposing hub
// response bodies in errors. The caller configures the credential and redirects.
func ReadFederationHubMetadata(ctx context.Context, client *http.Client, hubURL string, hubProjectID int64) (api.ProjectFederationBody, string, error) {
	apiClient, err := generated.NewDefaultClient(hubURL, runtime.WithHTTPClient(httpd.BoundedProbeDoer{Client: client, Limit: federationRebindResponseLimit}))
	if err != nil {
		return api.ProjectFederationBody{}, "", NewFederationReplicaError(ErrFederationReplicaInvalidInput, "build hub metadata request", "")
	}
	features := feddb.SupportedEventFeatures
	result, callErr := apiClient.GetFederationProjectMetadataWithResponse(ctx, &generated.GetFederationProjectMetadataRequestOptions{PathParams: &generated.GetFederationProjectMetadataPath{ProjectID: hubProjectID}, Header: &generated.GetFederationProjectMetadataHeaders{XKataEventFeatures: &features}})
	if busy := httpd.ForwardedHubBusy(callErr); busy != nil {
		return api.ProjectFederationBody{}, "", busy
	}
	if result == nil {
		return api.ProjectFederationBody{}, "", NewFederationReplicaError(ErrFederationReplicaHubUnavailable, "hub metadata request failed", "check the hub endpoint and retry")
	}
	response := result.HTTPResponse
	if response.StatusCode == http.StatusPreconditionRequired {
		return api.ProjectFederationBody{}, "", errors.Join(
			errFederationReplicaSigningRequired,
			NewFederationReplicaError(
				ErrFederationReplicaCredentialConflict,
				"hub requires signed federation requests",
				"configure federation request signing for this project and retry",
			),
		)
	}
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return api.ProjectFederationBody{}, "", NewFederationReplicaError(
			ErrFederationReplicaCredentialConflict,
			"hub rejected the federation enrollment",
			"check the hub and enrollment credentials",
		)
	}
	if response.StatusCode == http.StatusNotFound {
		return api.ProjectFederationBody{}, "", NewFederationReplicaError(
			ErrFederationReplicaBindingConflict,
			"hub does not contain the federation project",
			"check the hub and project",
		)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return api.ProjectFederationBody{}, "", NewFederationReplicaError(
			ErrFederationReplicaHubUnavailable,
			"hub metadata request returned an error",
			"check the hub endpoint and retry",
		)
	}
	var metadata api.ProjectFederationBody
	if err := json.Unmarshal(result.Body, &metadata); err != nil {
		return api.ProjectFederationBody{}, "", NewFederationReplicaError(
			ErrFederationReplicaHubUnavailable,
			"hub returned invalid federation metadata",
			"check the hub endpoint and retry",
		)
	}
	return metadata, response.Header.Get(feddb.EventFeaturesHeader), nil
}

// FederationHubClientFactory constructs an origin-pinned enrollment transport.
type FederationHubClientFactory func(context.Context, config.FederationCredential) (*http.Client, error)

// fetchFederationAdoptionMetadata verifies that the enrollment reaches the
// expected hub project and returns its advertised event features. It does not
// change the credential or project state.
func fetchFederationAdoptionMetadata(ctx context.Context, hubURL string, projectID int64, projectUID string, credential config.FederationCredential, factory FederationHubClientFactory) (string, error) {
	base, err := httpurl.CanonicalHTTPBaseURL(hubURL)
	credentialBase, credentialErr := httpurl.CanonicalHTTPBaseURL(credential.HubURL)
	if err != nil || credentialErr != nil || base != credentialBase || projectID <= 0 || credential.HubProjectID != projectID || credential.Token == "" {
		return "", NewFederationReplicaError(ErrFederationReplicaCredentialConflict, "federation enrollment target does not match the requested hub", "")
	}
	if factory == nil {
		return "", NewFederationReplicaError(ErrFederationReplicaHubUnavailable, "federation transport is unavailable", "")
	}
	ctx, cancel := context.WithTimeout(ctx, federationRebindRequestTimeout)
	defer cancel()
	client, err := factory(ctx, credential)
	if err != nil || client == nil {
		return "", NewFederationReplicaError(ErrFederationReplicaHubUnavailable, "federation transport is unavailable", "")
	}
	// Reject redirects even when the supplied client permits them; the
	// enrollment credential is valid only for the selected hub origin.
	probe := *client
	httpd.ObserveHubBusy(&probe)
	probe.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	metadata, features, err := ReadFederationHubMetadata(ctx, &probe, base, projectID)
	if err != nil {
		return "", err
	}
	if metadata.ProjectID != projectID || metadata.ProjectUID != projectUID {
		return "", NewFederationReplicaError(ErrFederationReplicaBindingConflict, "hub metadata identifies a different federation project", "")
	}
	return features, nil
}
