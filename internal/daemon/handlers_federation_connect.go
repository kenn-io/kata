package daemon

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/uid"
	"go.kenn.io/kata/pkg/client/generated"
)

func registerFederationBridgeConnect(humaAPI huma.API, cfg ServerConfig) {
	huma.Register(humaAPI, huma.Operation{OperationID: "connectFederationBridge", Method: http.MethodPost, Path: "/api/v1/federation/bridges", Summary: "Connect one project to a configured hub"}, func(ctx context.Context, in *api.ConnectFederationBridgeRequest) (*api.ConnectFederationBridgeResponse, error) {
		if err := ensureTokenAdminAllowed(ctx); err != nil {
			return nil, err
		}
		if in.Body.AdoptExisting {
			body, err := ResumeFederationAdoption(ctx, cfg, in)
			if err != nil {
				return nil, err
			}
			return &api.ConnectFederationBridgeResponse{Body: body}, nil
		}
		// The local account is owner-supplied bridge metadata. It is not the
		// bootstrap principal's attributed actor, and must not grant it ordinary
		// write authority elsewhere.
		actor := strings.TrimSpace(in.Body.Actor)
		if db.ValidateTokenActor(actor) != nil || config.ValidateProjectName(in.Body.ProjectName) != nil || strings.TrimSpace(in.Body.HubProject) == "" {
			return nil, api.NewError(400, "validation", "valid local account and project names are required", "", nil)
		}
		catalog, err := federationRebindCatalogByName(cfg.FederationCatalog, in.Body.HubCatalog)
		if err != nil {
			return nil, err
		}
		// The hub is addressed by its root origin. Equivalent spellings (host
		// case, an explicit default port) select it; a path, query or fragment
		// does not, because canonical base and origin then differ or fail.
		hubURL, err := httpurl.CanonicalHTTPOrigin(catalog.URL)
		base, baseErr := httpurl.CanonicalHTTPBaseURL(catalog.URL)
		if err != nil || baseErr != nil || base != hubURL || catalog.Local {
			return nil, api.NewError(400, "validation", "hub_catalog must select a remote root HTTP(S) origin", "", nil)
		}
		token, err := federationHubUserToken(catalog)
		if err != nil {
			return nil, err
		}
		// Pin both the authorization header and secret-bearing enrollment body.
		// No redirect is needed for the canonical root API paths.
		httpClient := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		policy := config.BearerPolicy{AllowInsecurePlaintext: catalog.AllowInsecure}
		if err := policy.ConfigureClient(httpClient, hubURL, token); err != nil {
			return nil, api.NewError(400, "validation", "hub credential target violates transport policy", "", nil)
		}
		observeHubBusy(httpClient)
		bridge, err := newFederationBridgeAPIClient(httpClient, hubURL)
		if err != nil {
			return nil, internalAPIError(err)
		}
		instanceResponse, callErr := bridge.InstanceWithResponse(ctx)
		var instanceRaw []byte
		if instanceResponse != nil {
			instanceRaw = instanceResponse.Body
		}
		var instance api.InstanceResponse
		if err := decodeFederationBridgeResponse(instanceRaw, callErr, &instance.Body); err != nil {
			return nil, err
		}
		peer := instance.Body
		if peer.RelayProtocolVersion != db.RelayProtocolVersion || peer.ProvenanceProtocolVersion != 1 || peer.EmbeddingArtifactProtocolVersion != 1 {
			return nil, api.NewError(409, "unsupported_relay_protocol", "hub does not support the required relay, provenance and embedding artifact protocols", "upgrade the selected hub before connecting", nil)
		}
		if !uid.Valid(peer.InstanceUID) || peer.InstanceUID == cfg.DB.InstanceUID() || (catalog.InstanceUID != "" && catalog.InstanceUID != peer.InstanceUID) {
			return nil, api.NewError(409, "hub_identity_conflict", "selected hub identity does not match the catalog", "", nil)
		}
		if !peer.WebUICapabilities.Writable {
			return nil, api.NewError(http.StatusConflict, "hub_readonly", "selected hub account is read-only", "use a writable hub account for bidirectional relay", nil)
		}
		if peer.Auth.Kind != string(PrincipalDBToken) || peer.Auth.Scope != nil || db.ValidateTokenActor(peer.Auth.Actor) != nil {
			return nil, api.NewError(403, "relay_user_credential_required", "selected hub requires an ordinary account credential", "", nil)
		}
		resolvedResponse, callErr := bridge.ResolveProjectWithResponse(ctx, &generated.ResolveProjectRequestOptions{Body: &generated.ResolveProjectBody{Name: &in.Body.HubProject}})
		var resolvedRaw []byte
		if resolvedResponse != nil {
			resolvedRaw = resolvedResponse.Body
		}
		var resolved api.ProjectResolveBody
		if err := decodeFederationBridgeResponse(resolvedRaw, callErr, &resolved); err != nil {
			return nil, err
		}
		relayProtocolVersion := int64(db.RelayProtocolVersion)
		metadataResponse, callErr := bridge.GetProjectFederationWithResponse(ctx, &generated.GetProjectFederationRequestOptions{
			PathParams: &generated.GetProjectFederationPath{ProjectID: resolved.Project.ID},
			Query:      &generated.GetProjectFederationQuery{RelayProtocolVersion: &relayProtocolVersion},
		})
		var metadataRaw []byte
		if metadataResponse != nil {
			metadataRaw = metadataResponse.Body
		}
		var metadata api.ProjectFederationBody
		if err := decodeFederationBridgeResponse(metadataRaw, callErr, &metadata); err != nil {
			return nil, err
		}
		if metadata.ProjectID != resolved.Project.ID || metadata.ProjectUID != resolved.Project.UID || !uid.Valid(metadata.ProjectUID) || metadata.ReplayHorizonEventID <= 0 {
			return nil, api.NewError(409, "hub_project_conflict", "hub returned inconsistent project metadata", "", nil)
		}
		localProject, err := federationBridgeProjectCollision(ctx, cfg.DB, metadata.ProjectUID, in.Body.ProjectName)
		if err != nil {
			return nil, err
		}
		if localProject.ID != 0 {
			if err := cfg.DB.CheckRelayProjectLinks(ctx, localProject.ID); err != nil {
				return nil, relayProjectLinksCheckError(err)
			}
		}
		signing, err := federationBridgeSigningSource(ctx, cfg, in, hubURL, metadata.ProjectUID, peer.FederationSigningRequired)
		if err != nil {
			return nil, err
		}
		body := api.FederationBridgeBody{HubCatalog: catalog.Name, HubURL: hubURL, HubInstanceUID: peer.InstanceUID, HubProjectUID: metadata.ProjectUID, HubProjectID: metadata.ProjectID, ProjectName: in.Body.ProjectName, LocalAccount: actor, UpstreamAccount: peer.Auth.Actor, Direction: "bidirectional", Status: "ready", HubLinksChecked: metadata.RelayLinksChecked}
		if in.Body.Preflight {
			return &api.ConnectFederationBridgeResponse{Body: body}, nil
		}
		credentials := cfg.federationCredentialStore()
		credential, err := reserveFederationBridgeCredential(ctx, cfg.DB, credentials, body, catalog.AllowInsecure, signing)
		if err != nil {
			return nil, err
		}
		finishEnrollment, err := beginFederationBridgeEnrollment(ctx, cfg.DB, credentials, in.Body.ProjectName, metadata.ProjectUID, credential)
		if err != nil {
			return nil, err
		}
		// An explicit connect may rebind the retained narrow grant to the selected account credential.
		rebindParent := true
		grantResponse, callErr := bridge.CreateFederationEnrollmentWithResponse(ctx, &generated.CreateFederationEnrollmentRequestOptions{Body: &generated.CreateFederationEnrollmentBody{
			ProjectID: metadata.ProjectID, SpokeInstanceUID: cfg.DB.InstanceUID(), Capabilities: "claim,pull,push", Token: &credential.Token,
			Relay: &generated.RelayEnrollmentOptions{ProtocolVersion: int64(db.RelayProtocolVersion), ServeDownstream: &in.Body.ServeDownstream, RebindParent: &rebindParent},
		}})
		// Drain only the remote enrollment request. Local setup has its own
		// leave-state revalidation around the project transport gate; holding
		// this drain through that gate would deadlock a leave waiting to proceed.
		finishEnrollment()
		var grantRaw []byte
		if grantResponse != nil {
			grantRaw = grantResponse.Body
		}
		var grant api.FederationEnrollmentOut
		if err := decodeFederationBridgeResponse(grantRaw, callErr, &grant); err != nil {
			return nil, err
		}
		if grant.Relay == nil || grant.Actor != peer.Auth.Actor || grant.SpokeInstanceUID != cfg.DB.InstanceUID() || grant.ProjectID == nil || *grant.ProjectID != metadata.ProjectID || grant.Token != credential.Token || grant.Capabilities != "claim,pull,push" || grant.Relay.UpstreamInstanceUID != peer.InstanceUID || grant.Relay.Root.ProjectUID != metadata.ProjectUID {
			return nil, api.NewError(409, "invalid_relay_grant", "hub returned an inconsistent relay grant", "retry with the same selected account and project", nil)
		}
		expectedCredential := credential
		credential.RelayEnrollmentPending = false
		result, err := EnsureFederationReplica(ctx, cfg.DB, credentials, cfg.FederationWake, EnsureFederationReplicaParams{
			HubClientFactory: cfg.FederationHubClient,
			HubURL:           hubURL, HubProjectID: metadata.ProjectID, HubProjectUID: metadata.ProjectUID,
			ProjectName: in.Body.ProjectName, ReplayHorizonEventID: metadata.ReplayHorizonEventID,
			Credential: credential, ExpectedCredential: &expectedCredential, PushEnabled: true,
			Relay: grant.Relay, RelayLocalActor: actor, RelayServeDownstream: in.Body.ServeDownstream,
			ProjectEventSink: func(event db.Event) { deliverProjectMutation(cfg, &event) },
			ProjectResetSink: cfg.Publish().Reset,
		})
		if err != nil {
			return nil, federationReplicaAPIError(err)
		}
		body.Status = "connected"
		body.ProjectID = result.Project.ID
		return &api.ConnectFederationBridgeResponse{Body: body}, nil
	})
}

func beginFederationBridgeEnrollment(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	projectName, projectUID string,
	expected config.FederationCredential,
) (func(), error) {
	key := federationReplicaOperationKey(store, projectName, expected)
	ensureFederationReplicaMu.Lock()
	defer ensureFederationReplicaMu.Unlock()
	state := federationReplicaTransitions.state(key)
	if state == federationReplicaLeavePending {
		return nil, federationReplicaAPIError(federationReplicaTransitions.leaveBlockedError(key))
	}
	current, found, err := credentials.FederationCredential(ctx, projectUID)
	if err != nil {
		return nil, api.NewError(http.StatusServiceUnavailable, "federation_credentials_unavailable", "cannot read bridge credential before enrollment", "retry the same bridge connection", nil)
	}
	if !found || !current.Equal(expected) {
		return nil, api.NewError(http.StatusConflict, "federation_credential_conflict", "bridge credential changed before enrollment", "retry after resolving the current bridge state", nil)
	}
	if state == federationReplicaLeft {
		// An explicit connect is the operator action that rejoins a completed
		// leave. Clear that terminal state only after the fresh reservation was
		// verified, then register the hub request under the same mutex.
		federationReplicaTransitions.clearLeave(key)
	}
	finish := federationReplicaTransitions.registerHubOperationLocked(key)
	return func() {
		ensureFederationReplicaMu.Lock()
		defer ensureFederationReplicaMu.Unlock()
		finish()
	}, nil
}

func federationBridgeProjectCollision(ctx context.Context, store db.Storage, projectUID, name string) (db.Project, error) {
	project, err := store.ProjectByNameIncludingArchived(ctx, name)
	if err == nil && project.UID != projectUID {
		return db.Project{}, api.NewError(409, "project_name_collision", "local project name belongs to another project", "choose a different local project name", nil)
	}
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return db.Project{}, internalAPIError(err)
	}
	project, err = store.ProjectByUID(ctx, projectUID)
	if err == nil && (project.Name != name || project.DeletedAt != nil) {
		return db.Project{}, api.NewError(409, "project_identity_collision", "shared project already exists under another name or is archived", "resolve the existing local project before connecting", nil)
	}
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return db.Project{}, internalAPIError(err)
	}
	if errors.Is(err, db.ErrNotFound) {
		return db.Project{}, nil
	}
	return project, nil
}

func federationBridgePendingCredentialCollision(
	ctx context.Context,
	credentials config.FederationCredentialStore,
	projectUID, name string,
) error {
	reader, ok := credentials.(config.FederationRelayPendingMetadataReader)
	if !ok {
		return api.NewError(http.StatusServiceUnavailable, "federation_credentials_unavailable", "credential storage cannot check pending bridge names", "configure pending bridge metadata lookup before connecting", nil)
	}
	pendingUID, _, found, err := reader.PendingRelayCredentialMetadata(ctx, name)
	if errors.Is(err, config.ErrFederationCredentialConflict) {
		return api.NewError(409, "federation_credential_conflict", "multiple pending bridge credentials reserve this local project name", "resolve pending bridge setup before connecting", nil)
	}
	if err != nil {
		return api.NewError(http.StatusServiceUnavailable, "federation_credentials_unavailable", "cannot check pending bridge names before enrollment", "retry after credential storage is available", nil)
	}
	if found && pendingUID != projectUID {
		return api.NewError(409, "federation_credential_conflict", "another pending bridge enrollment reserves this local project name", "resolve pending bridge setup before connecting to a different hub project", nil)
	}
	return nil
}

func reserveFederationBridgeCredential(ctx context.Context, store db.Storage, credentials config.FederationCredentialStore, body api.FederationBridgeBody, allowInsecure bool, signing *signingpolicy.Source) (config.FederationCredential, error) {
	if credentials == nil {
		return config.FederationCredential{}, api.NewError(503, "federation_credentials_unavailable", "federation credential storage is unavailable", "", nil)
	}
	ensureFederationReplicaMu.Lock()
	defer ensureFederationReplicaMu.Unlock()
	key := federationReplicaTransitionKey(store, body.ProjectName)
	if federationReplicaTransitions.state(key) == federationReplicaLeavePending {
		return config.FederationCredential{}, federationReplicaAPIError(federationReplicaTransitions.leaveBlockedError(key))
	}
	if _, err := federationBridgeProjectCollision(ctx, store, body.HubProjectUID, body.ProjectName); err != nil {
		return config.FederationCredential{}, err
	}
	if err := federationBridgePendingCredentialCollision(
		ctx, credentials, body.HubProjectUID, body.ProjectName,
	); err != nil {
		return config.FederationCredential{}, err
	}
	current, found, err := credentials.FederationCredential(ctx, body.HubProjectUID)
	if err != nil {
		return config.FederationCredential{}, internalAPIError(err)
	}
	if found {
		if current.LeavePending || current.NativeLeave != nil || current.Provider != nil || current.HubURL != body.HubURL || current.HubProjectID != body.HubProjectID || current.Actor != body.UpstreamAccount || current.HubCatalog != body.HubCatalog || current.SpokeProjectName != body.ProjectName || current.RequestedActor != body.LocalAccount || current.AllowInsecure != allowInsecure || current.Capabilities != "claim,pull,push" || current.Token == "" {
			return config.FederationCredential{}, api.NewError(409, "federation_credential_conflict", "existing project credential differs from the selected bridge", "resolve the existing binding before connecting", nil)
		}
		if current.Signing != nil || signing == nil {
			return current, nil
		}
		// A retry may add the signing source the retained candidate lacked.
		replacer, ok := credentials.(config.FederationCredentialReplacer)
		if !ok {
			return config.FederationCredential{}, api.NewError(503, "federation_credentials_unavailable", "credential storage cannot add a signing source to the retained bridge credential", "", nil)
		}
		replacement := current
		replacement.Signing = signing
		if err := replacer.ReplaceFederationCredential(ctx, config.FederationCredentialReplacement{ProjectUID: body.HubProjectUID, Expected: current, Replacement: replacement}); err != nil {
			return config.FederationCredential{}, api.NewError(503, "federation_credentials_unavailable", "cannot retain the bridge signing source", "", nil)
		}
		return replacement, nil
	}
	token, err := newPlaintextToken()
	if err != nil {
		return config.FederationCredential{}, internalAPIError(err)
	}
	current = config.FederationCredential{HubURL: body.HubURL, HubProjectID: body.HubProjectID, Token: token, Capabilities: "claim,pull,push", Actor: body.UpstreamAccount, AllowInsecure: allowInsecure, HubCatalog: body.HubCatalog, RequestedActor: body.LocalAccount, SpokeProjectName: body.ProjectName, RelayEnrollmentPending: true, Signing: signing}
	if err := credentials.StoreFederationCredential(ctx, body.HubProjectUID, current); err != nil {
		return config.FederationCredential{}, api.NewError(503, "federation_credentials_unavailable", "cannot retain enrollment retry identity", "", nil)
	}
	return current, nil
}

// federationBridgeSigningSource resolves the source that signs this bridge's
// relay requests: the request's source, validated on this daemon, or the one
// already retained for the hub project. The hub registers that key by the
// bridge's enrollment ID. A hub that requires signing refuses a bridge without
// a source before any credential is saved.
func federationBridgeSigningSource(ctx context.Context, cfg ServerConfig, in *api.ConnectFederationBridgeRequest, hubURL, hubProjectUID string, hubRequiresSigning bool) (*signingpolicy.Source, error) {
	var requested *signingpolicy.Source
	if in.Body.SigningKeyID != "" || in.Body.SigningKeyFile != "" || in.Body.SigningKeyEnv != "" {
		if err := requireSigningSourceAuthority(ctx); err != nil {
			return nil, err
		}
		if in.Body.SigningKeyFile != "" && !filepath.IsAbs(in.Body.SigningKeyFile) {
			return nil, api.NewError(http.StatusBadRequest, "validation", "signing_key_file must be an absolute path on the daemon", "", nil)
		}
		source := signingpolicy.Source{KeyID: in.Body.SigningKeyID, KeyFile: in.Body.SigningKeyFile, KeyEnv: in.Body.SigningKeyEnv, HubURL: hubURL}
		if err := signingpolicy.ValidatePolicy(hubURL, []signingpolicy.Key{{Source: source, EnrollmentID: 1}}); err != nil {
			return nil, api.NewError(http.StatusBadRequest, "validation", "invalid or unavailable federation signing source on the daemon", "signing needs an HTTPS hub and a readable secret of at least 64 bytes in the daemon's environment or an owner-only file", nil)
		}
		requested = &source
	}
	var retained *signingpolicy.Source
	if credentials := cfg.federationCredentialStore(); credentials != nil {
		current, found, err := credentials.FederationCredential(ctx, hubProjectUID)
		if err != nil {
			return nil, api.NewError(http.StatusServiceUnavailable, "federation_credentials_unavailable", "cannot read the retained bridge signing source", "retry the same bridge connection", nil)
		}
		if found {
			retained = current.Signing
		}
	}
	switch {
	case retained != nil && requested != nil && *retained != *requested:
		return nil, api.NewError(http.StatusConflict, "federation_credential_conflict", "retained bridge credential already selects a different signing source", fmt.Sprintf("change it with `kata federation signing configure --project-uid %s ...` or connect without signing flags to keep it", hubProjectUID), nil)
	case retained != nil:
		return retained, nil
	case requested != nil:
		return requested, nil
	case hubRequiresSigning:
		return nil, api.NewError(http.StatusConflict, "hub_signing_required",
			"selected hub requires federation request signing and this bridge has no signing source",
			fmt.Sprintf("connect with --signing-key-id <key-id> and --signing-key-env <var> or --signing-key-file <absolute-path>, or select a source for a retained bridge credential with `kata federation signing configure --project-uid %s --key-id <key-id> --key-env <var>`; the hub operator registers that key for this bridge's enrollment ID", hubProjectUID), nil)
	}
	return nil, nil
}

// Use the existing bounded JSON transport conventions; never echo upstream
// response bodies because they can contain credentials or private diagnostics.
// Generated routes reuse the already origin-pinned, redirect-rejecting client.
// The doer retains the original response bounds and performs one HTTP attempt.
func newFederationBridgeAPIClient(client *http.Client, baseURL string) (*generated.Client, error) {
	return generated.NewDefaultClient(baseURL, runtime.WithHTTPClient(federationBridgeDoer{client}))
}

type federationBridgeDoer struct{ client *http.Client }

func (d federationBridgeDoer) Do(ctx context.Context, request *http.Request) (*http.Response, error) {
	response, err := d.client.Do(request.WithContext(ctx)) //nolint:gosec // G704: generated routes use the explicitly configured, origin-pinned hub client.
	if err != nil {
		if busy := forwardedHubBusy(err); busy != nil {
			return nil, busy
		}
		return nil, api.NewError(503, "hub_unavailable", "selected hub request failed", "retry the same bridge connection", nil)
	}
	originalBody := response.Body
	defer func() { _ = originalBody.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if response.StatusCode == http.StatusConflict {
			raw, readErr := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
			var envelope api.ErrorEnvelope
			if readErr == nil && len(raw) <= 1<<20 && json.Unmarshal(raw, &envelope) == nil && envelope.Error.Code == "relay_cross_project_links" {
				// Map only this public conflict to its known, endpoint-free message and
				// remedy. Never forward arbitrary upstream diagnostic text or data.
				failure := api.NewRelayCrossProjectLinksError("hub")
				failure.Data = map[string]any{"hub_status": response.StatusCode}
				return nil, failure
			}
		}
		return nil, federationBridgeHubRejection(response.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	if err != nil || len(raw) > 1<<20 {
		return nil, api.NewError(502, "invalid_hub_response", "selected hub returned an invalid response", "", nil)
	}
	response.Body = io.NopCloser(bytes.NewReader(raw))
	return response, nil
}

// A hub rejection is an upstream failure: the local daemon accepted the caller,
// then the hub refused what the daemon sent. Returning the hub's own 3xx or
// 4xx would make a hub 401, 403 or 404 look like a local authorization or
// lookup failure, so those become 502 with the hub status in data. A hub 5xx
// stays a retryable server status. The known relay link conflict is handled
// separately with a safe public message and remains a 409.
func federationBridgeHubRejection(status int) *api.APIError {
	data := map[string]any{"hub_status": status}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusPreconditionRequired:
		return api.NewError(http.StatusBadGateway, "hub_credential_rejected", "selected hub rejected the presented credential", "check the hub account, its project access and the hub's signing policy", data)
	case status < 500:
		status = http.StatusBadGateway
	}
	return api.NewError(status, "hub_request_rejected", "selected hub rejected the request", "check account access and selected project", data)
}

// federationBridgeHubStatus returns the hub's HTTP status for a hub rejection.
func federationBridgeHubStatus(err error) (int, bool) {
	apiErr, ok := errors.AsType[*api.APIError](err)
	if !ok {
		return 0, false
	}
	status, ok := apiErr.Data["hub_status"].(int)
	return status, ok
}

func decodeFederationBridgeResponse(raw []byte, callErr error, output any) error {
	if callErr != nil {
		if busy := forwardedHubBusy(callErr); busy != nil {
			return busy
		}
		if apiErr, ok := errors.AsType[*api.APIError](callErr); ok {
			return apiErr
		}
		return api.NewError(502, "invalid_hub_response", "selected hub returned an invalid response", "", nil)
	}
	if json.Unmarshal(raw, output) != nil {
		return api.NewError(502, "invalid_hub_response", "selected hub returned an invalid response", "", nil)
	}
	return nil
}

// federationHubUserToken resolves the selected hub's user credential with the
// catalog's token > token_file > token_env precedence. A failed selected source
// never falls back, and its host path or variable name stays on the daemon.
func federationHubUserToken(catalog config.CatalogDaemonConfig) (string, error) {
	token, err := catalog.ClientToken()
	if err != nil {
		message := "selected hub user credential is unavailable"
		if source, ok := errors.AsType[*config.CredentialSourceError](err); ok {
			message += ": " + source.Reason
		}
		return "", api.NewError(400, "hub_credential_required", message, "", nil)
	}
	if token == "" {
		return "", api.NewError(400, "hub_credential_required", "selected hub has no user credential", "", nil)
	}
	return token, nil
}
