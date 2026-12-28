package replica

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federationcoord"
	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/pkg/client/generated"
)

const (
	federationRebindRequestTimeout = 15 * time.Second
	federationRebindResponseLimit  = 1 << 20
)

var (
	// ErrFederationReplicaHubUnavailable classifies a target transport or
	// server failure without exposing the remote response body.
	ErrFederationReplicaHubUnavailable = errors.New("federation hub unavailable")

	newFederationRebindHTTPClient = func(
		_ context.Context, baseURL, token string,
	) (*http.Client, error) {
		httpClient := &http.Client{
			Transport: httpurl.TransportFor(baseURL),
			Timeout:   federationRebindRequestTimeout,
		}
		if err := (config.BearerPolicy{}).ConfigureClient(httpClient, baseURL, token); err != nil {
			return nil, err
		}
		return httpClient, nil
	}
)

// FederationRebindState describes whether one call performed the whole local
// transition, resumed a half-migrated transition, or validated a target that
// was already fully converged.
type FederationRebindState string

const (
	// FederationRebindStateRebound means both local stores moved in this call.
	FederationRebindStateRebound FederationRebindState = "rebound"
	// FederationRebindStateResumed means this call completed a partial move.
	FederationRebindStateResumed FederationRebindState = "resumed"
	// FederationRebindStateUnchanged means both stores already named the target.
	FederationRebindStateUnchanged FederationRebindState = "unchanged"
)

// RebindFederationReplicaParams selects one spoke and one server-owned catalog
// entry. The request-facing API supplies the catalog entry by name; it never
// supplies a raw URL or credential directly.
type RebindFederationReplicaParams struct {
	ProjectID     int64
	HubCatalog    config.CatalogDaemonConfig
	FetchMetadata httpd.FederationRebindMetadataFetcher
}

// RebindFederationReplicaResult reports the converged local state.
type RebindFederationReplicaResult struct {
	Project        db.Project
	Binding        db.FederationBinding
	PreviousHubURL string
	State          FederationRebindState
}

type federationRebindLocalState struct {
	credentialTarget bool
	bindingTarget    bool
	sourceHubURL     string
	sourceInsecure   bool
}

// RebindFederationReplica validates a catalog-owned HTTPS target against the
// existing enrollment before converging credential and binding endpoint state.
func RebindFederationReplica(
	ctx context.Context,
	store db.Storage,
	credentials config.FederationCredentialStore,
	p RebindFederationReplicaParams,
) (RebindFederationReplicaResult, error) {
	targetURL, err := validateFederationRebindCatalog(p.HubCatalog)
	if err != nil {
		return RebindFederationReplicaResult{}, err
	}
	if p.ProjectID <= 0 {
		return RebindFederationReplicaResult{}, NewFederationReplicaError(
			ErrFederationReplicaInvalidInput, "project_id is required", "",
		)
	}
	if credentials == nil {
		return RebindFederationReplicaResult{}, CredentialIOError(
			"read federation credential before rebind",
		)
	}
	replacer, ok := credentials.(config.FederationCredentialReplacer)
	if !ok {
		return RebindFederationReplicaResult{}, CredentialIOError(
			"credential store lacks exact replacement support",
		)
	}

	EnsureFederationReplicaMu.Lock()
	project, err := store.ProjectByID(ctx, p.ProjectID)
	if err != nil {
		EnsureFederationReplicaMu.Unlock()
		if errors.Is(err, db.ErrNotFound) {
			return RebindFederationReplicaResult{}, NewFederationReplicaError(
				errFederationReplicaProjectNotFound,
				"federation replica project was not found",
				"",
			)
		}
		return RebindFederationReplicaResult{}, fmt.Errorf(
			"read federation replica project before rebind: %w", err,
		)
	}
	key := FederationReplicaTransitionKey(store, project.Name)
	// Rebind reports one message for both leave states; it does not use
	// leaveBlockedError, whose wording distinguishes them for config-driven
	// hub operations.
	if FederationReplicaTransitions.State(key) != FederationReplicaIdle {
		EnsureFederationReplicaMu.Unlock()
		return RebindFederationReplicaResult{}, NewFederationReplicaError(
			ErrFederationReplicaLeavePending,
			"explicit federation leave is pending",
			"",
		)
	}
	binding, err := store.FederationBindingByProject(ctx, p.ProjectID)
	if err != nil {
		EnsureFederationReplicaMu.Unlock()
		if errors.Is(err, db.ErrNotFound) {
			return RebindFederationReplicaResult{}, NewFederationReplicaError(
				ErrFederationReplicaBindingConflict,
				"project has no federation binding",
				"",
			)
		}
		return RebindFederationReplicaResult{}, fmt.Errorf(
			"read federation binding before rebind: %w", err,
		)
	}
	if binding.Role != db.FederationRoleSpoke {
		EnsureFederationReplicaMu.Unlock()
		return RebindFederationReplicaResult{}, db.ErrFederationNotSpoke
	}
	credential, found, err := credentials.FederationCredential(ctx, project.UID)
	if err != nil {
		EnsureFederationReplicaMu.Unlock()
		if errors.Is(err, config.ErrFederationCredentialConflict) {
			return RebindFederationReplicaResult{}, NewFederationReplicaError(
				ErrFederationReplicaCredentialConflict,
				"federation credential changed before rebind",
				"",
			)
		}
		return RebindFederationReplicaResult{}, CredentialIOError(
			"read federation credential before rebind",
		)
	}
	if !found || strings.TrimSpace(credential.Token) == "" {
		EnsureFederationReplicaMu.Unlock()
		return RebindFederationReplicaResult{}, NewFederationReplicaError(
			ErrFederationReplicaCredentialConflict,
			"federation enrollment credential is missing",
			"",
		)
	}
	if credential.NativeLeave != nil {
		EnsureFederationReplicaMu.Unlock()
		return RebindFederationReplicaResult{}, NewFederationReplicaError(
			ErrFederationReplicaLeavePending,
			"explicit federation leave is pending",
			"abort or finish the leave before reconnecting",
		)
	}
	if err := validateFederationRebindIdentity(project, binding, credential, p.HubCatalog.Name); err != nil {
		EnsureFederationReplicaMu.Unlock()
		return RebindFederationReplicaResult{}, err
	}
	localState, err := classifyFederationRebindState(binding, credential, targetURL)
	if err != nil {
		EnsureFederationReplicaMu.Unlock()
		return RebindFederationReplicaResult{}, err
	}
	targetCredential := credential
	targetCredential.HubURL = targetURL
	targetCredential.AllowInsecure = false
	if !localState.credentialTarget || !localState.bindingTarget {
		targetCredential.HubCatalog = p.HubCatalog.Name
	}
	finishOperation := FederationReplicaTransitions.registerHubOperation(key)
	EnsureFederationReplicaMu.Unlock()
	defer finishOperation()

	fetchMetadata := p.FetchMetadata
	if fetchMetadata == nil {
		fetchMetadata = func(ctx context.Context, base, token string, id int64) (api.ProjectFederationBody, error) {
			return FetchFederationRebindMetadata(ctx, base, token, id, credential.Signing)
		}
	}
	metadata, err := fetchMetadata(
		ctx, targetURL, credential.Token, binding.HubProjectID,
	)
	if err != nil {
		return RebindFederationReplicaResult{}, err
	}
	if metadata.ProjectID != binding.HubProjectID || metadata.ProjectUID != binding.HubProjectUID {
		return RebindFederationReplicaResult{}, NewFederationReplicaError(
			ErrFederationReplicaBindingConflict,
			"replacement endpoint returned a different federation project identity",
			"use federation leave and join for a different hub project",
		)
	}

	finishSyncDrain, err := federationcoord.BeginRebind(
		ctx,
		federationcoord.Key(store.InstanceUID(), project.ID),
		store,
		project.ID,
	)
	if err != nil {
		return RebindFederationReplicaResult{}, fmt.Errorf(
			"coordinate federation endpoint rebind: %w", err,
		)
	}
	defer finishSyncDrain()
	EnsureFederationReplicaMu.Lock()
	defer EnsureFederationReplicaMu.Unlock()
	if FederationReplicaTransitions.State(key) != FederationReplicaIdle {
		return RebindFederationReplicaResult{}, NewFederationReplicaError(
			ErrFederationReplicaLeavePending,
			"explicit federation leave began during rebind validation",
			"retry after resolving the leave operation",
		)
	}
	currentCredential, found, err := credentials.FederationCredential(ctx, project.UID)
	if err != nil {
		return RebindFederationReplicaResult{}, CredentialIOError(
			"reread federation credential after rebind validation",
		)
	}
	if !found || currentCredential.LeavePending || currentCredential.NativeLeave != nil {
		return RebindFederationReplicaResult{}, NewFederationReplicaError(
			ErrFederationReplicaLeavePending,
			"federation credential is pending leave",
			"",
		)
	}
	if !currentCredential.Equal(credential) && !currentCredential.Equal(targetCredential) {
		return RebindFederationReplicaResult{}, NewFederationReplicaError(
			ErrFederationReplicaCredentialConflict,
			"federation credential changed during rebind validation",
			"retry with the current credential state",
		)
	}
	currentBinding, err := store.FederationBindingByProject(ctx, project.ID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return RebindFederationReplicaResult{}, NewFederationReplicaError(
				ErrFederationReplicaBindingConflict,
				"federation binding disappeared during rebind validation",
				"",
			)
		}
		return RebindFederationReplicaResult{}, fmt.Errorf(
			"reread federation binding after rebind validation: %w", err,
		)
	}
	if err := validateFederationRebindBindingState(
		currentBinding, binding, localState, targetURL,
	); err != nil {
		return RebindFederationReplicaResult{}, err
	}
	if err := replacer.ReplaceFederationCredential(ctx, config.FederationCredentialReplacement{
		ProjectUID: project.UID, Expected: credential, Replacement: targetCredential,
	}); err != nil {
		if errors.Is(err, config.ErrFederationCredentialConflict) {
			return RebindFederationReplicaResult{}, NewFederationReplicaError(
				ErrFederationReplicaCredentialConflict,
				"federation credential changed before replacement",
				"retry with the current credential state",
			)
		}
		return RebindFederationReplicaResult{}, CredentialIOError(
			"replace federation credential during rebind",
		)
	}
	// Classification compares canonical endpoints, but storage CAS must use the
	// exact post-drain spelling and security flag that were actually persisted.
	rebound, err := store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{
		ProjectID:             project.ID,
		ExpectedHubURL:        currentBinding.HubURL,
		ExpectedAllowInsecure: currentBinding.AllowInsecure,
		HubProjectID:          binding.HubProjectID,
		HubProjectUID:         binding.HubProjectUID,
		TargetHubURL:          targetURL,
	})
	if err != nil {
		switch {
		case errors.Is(err, db.ErrFederationRebindConflict):
			return RebindFederationReplicaResult{}, NewFederationReplicaError(
				ErrFederationReplicaBindingConflict,
				"federation binding changed before replacement",
				"retry with the current binding state",
			)
		case errors.Is(err, db.ErrFederationNotSpoke):
			return RebindFederationReplicaResult{}, db.ErrFederationNotSpoke
		default:
			return RebindFederationReplicaResult{}, fmt.Errorf(
				"replace federation binding during rebind: %w", err,
			)
		}
	}

	state := FederationRebindStateRebound
	if localState.credentialTarget && localState.bindingTarget {
		state = FederationRebindStateUnchanged
	} else if localState.credentialTarget || localState.bindingTarget {
		state = FederationRebindStateResumed
	}
	return RebindFederationReplicaResult{
		Project: project, Binding: rebound,
		PreviousHubURL: localState.sourceHubURL,
		State:          state,
	}, nil
}

func validateFederationRebindCatalog(catalog config.CatalogDaemonConfig) (string, error) {
	if strings.TrimSpace(catalog.Name) == "" {
		return "", NewFederationReplicaError(
			ErrFederationReplicaInvalidInput, "hub catalog name is required", "",
		)
	}
	if catalog.Local {
		return "", NewFederationReplicaError(
			ErrFederationReplicaInvalidInput, "hub catalog entry must be remote", "",
		)
	}
	normalized, err := canonicalFederationRebindBaseURL(catalog.URL)
	if err != nil {
		return "", NewFederationReplicaError(
			ErrFederationReplicaInvalidInput, "hub catalog URL is invalid", "",
		)
	}
	parsed, err := url.Parse(normalized)
	if err != nil || parsed.Scheme != "https" {
		return "", NewFederationReplicaError(
			ErrFederationReplicaInvalidInput,
			"federation rebind requires an HTTPS hub catalog URL",
			"",
		)
	}
	return normalized, nil
}

func validateFederationRebindIdentity(
	project db.Project,
	binding db.FederationBinding,
	credential config.FederationCredential,
	catalogName string,
) error {
	if binding.HubProjectID <= 0 || binding.HubProjectUID == "" ||
		binding.HubProjectUID != project.UID || credential.HubProjectID != binding.HubProjectID {
		return NewFederationReplicaError(
			ErrFederationReplicaBindingConflict,
			"local federation identity is inconsistent",
			"use federation leave and join to repair project identity",
		)
	}
	if credential.LeavePending {
		return NewFederationReplicaError(
			ErrFederationReplicaLeavePending,
			"federation credential is pending leave",
			"",
		)
	}
	if credential.ManagedByConfig && strings.TrimSpace(credential.HubCatalog) != strings.TrimSpace(catalogName) {
		return NewFederationReplicaError(
			ErrFederationReplicaCredentialConflict,
			"config-managed federation credential belongs to another hub catalog",
			"select the credential's existing hub catalog or update the declarative mapping",
		)
	}
	return nil
}

func classifyFederationRebindState(
	binding db.FederationBinding,
	credential config.FederationCredential,
	targetURL string,
) (federationRebindLocalState, error) {
	bindingURL, err := canonicalFederationRebindBaseURL(binding.HubURL)
	if err != nil {
		return federationRebindLocalState{}, NewFederationReplicaError(
			ErrFederationReplicaBindingConflict,
			"existing federation binding has an invalid hub URL",
			"",
		)
	}
	credentialURL, err := canonicalFederationRebindBaseURL(credential.HubURL)
	if err != nil {
		return federationRebindLocalState{}, NewFederationReplicaError(
			ErrFederationReplicaCredentialConflict,
			"existing federation credential has an invalid hub URL",
			"",
		)
	}
	state := federationRebindLocalState{
		bindingTarget:    bindingURL == targetURL && !binding.AllowInsecure,
		credentialTarget: credentialURL == targetURL && !credential.AllowInsecure,
	}
	if !state.bindingTarget {
		state.sourceHubURL = binding.HubURL
		state.sourceInsecure = binding.AllowInsecure
	}
	if !state.credentialTarget {
		if state.sourceHubURL == "" {
			state.sourceHubURL = credential.HubURL
			state.sourceInsecure = credential.AllowInsecure
		} else {
			sourceURL, sourceErr := canonicalFederationRebindBaseURL(state.sourceHubURL)
			// Pre-persistence bindings keep their same-endpoint plaintext opt-in
			// only in the credential; federation transport already honors it.
			legacyCredentialOnlyInsecure := !state.sourceInsecure && credential.AllowInsecure
			if sourceErr != nil || sourceURL != credentialURL ||
				(state.sourceInsecure != credential.AllowInsecure && !legacyCredentialOnlyInsecure) {
				return federationRebindLocalState{}, NewFederationReplicaError(
					ErrFederationReplicaBindingConflict,
					"binding and credential disagree on the current federation endpoint",
					"resolve the conflicting local state before rebind",
				)
			}
		}
	}
	if state.sourceHubURL == "" {
		state.sourceHubURL = targetURL
		state.sourceInsecure = false
	}
	return state, nil
}

func validateFederationRebindBindingState(
	current db.FederationBinding,
	snapshot db.FederationBinding,
	state federationRebindLocalState,
	targetURL string,
) error {
	if current.Role != db.FederationRoleSpoke {
		return db.ErrFederationNotSpoke
	}
	if current.ProjectID != snapshot.ProjectID ||
		current.HubProjectID != snapshot.HubProjectID ||
		current.HubProjectUID != snapshot.HubProjectUID {
		return NewFederationReplicaError(
			ErrFederationReplicaBindingConflict,
			"federation binding identity changed during rebind validation",
			"",
		)
	}
	normalized, err := canonicalFederationRebindBaseURL(current.HubURL)
	if err != nil {
		return NewFederationReplicaError(
			ErrFederationReplicaBindingConflict,
			"federation binding endpoint became invalid during rebind validation",
			"",
		)
	}
	if normalized == targetURL && !current.AllowInsecure {
		return nil
	}
	sourceURL, _ := canonicalFederationRebindBaseURL(state.sourceHubURL)
	if normalized == sourceURL && current.AllowInsecure == state.sourceInsecure {
		return nil
	}
	return NewFederationReplicaError(
		ErrFederationReplicaBindingConflict,
		"federation binding endpoint changed during rebind validation",
		"retry with the current binding state",
	)
}

func canonicalFederationRebindBaseURL(raw string) (string, error) {
	return httpurl.CanonicalHTTPBaseURL(raw)
}

// FetchFederationRebindMetadata reads the project's metadata from a
// replacement hub URL.
func FetchFederationRebindMetadata(
	ctx context.Context,
	hubURL string,
	token string,
	hubProjectID int64,
	signing *signingpolicy.Source,
) (api.ProjectFederationBody, error) {
	httpClient, err := newFederationRebindHTTPClient(ctx, hubURL, token)
	if err != nil {
		return api.ProjectFederationBody{}, NewFederationReplicaError(
			ErrFederationReplicaHubUnavailable,
			"configure replacement hub transport",
			"check the HTTPS catalog endpoint",
		)
	}
	if err := configureFederationRebindRedirects(httpClient, hubURL); err != nil {
		return api.ProjectFederationBody{}, NewFederationReplicaError(
			ErrFederationReplicaHubUnavailable,
			"configure replacement hub redirect policy",
			"check the HTTPS catalog endpoint",
		)
	}
	if signing != nil {
		if signing.HubURL != "" {
			pinnedHubURL, pinErr := canonicalFederationRebindBaseURL(signing.HubURL)
			requestedHubURL, requestedErr := canonicalFederationRebindBaseURL(hubURL)
			if pinErr == nil && requestedErr == nil && pinnedHubURL != requestedHubURL {
				return api.ProjectFederationBody{}, NewFederationReplicaError(
					ErrFederationReplicaInvalidInput,
					"federation signing source is pinned to a different hub base",
					"Run kata federation signing configure --project-uid <local-project-uid> with the existing --key-id and --key-env or --key-file, and --hub-url <new-https-base>, then retry.",
				)
			}
		}
		if err := federationsigning.ConfigureClient(httpClient, hubURL, token, *signing); err != nil {
			return api.ProjectFederationBody{}, err
		}
	}
	httpd.ObserveHubBusy(httpClient)
	apiClient, err := generated.NewDefaultClient(hubURL, runtime.WithHTTPClient(httpd.BoundedProbeDoer{Client: httpClient, Limit: federationRebindResponseLimit}))
	if err != nil {
		return api.ProjectFederationBody{}, NewFederationReplicaError(ErrFederationReplicaInvalidInput, "build replacement hub metadata request", "")
	}
	features := db.SupportedEventFeatures
	result, callErr := apiClient.GetFederationProjectMetadataWithResponse(ctx, &generated.GetFederationProjectMetadataRequestOptions{PathParams: &generated.GetFederationProjectMetadataPath{ProjectID: hubProjectID}, Header: &generated.GetFederationProjectMetadataHeaders{XKataEventFeatures: &features}})
	if busy := httpd.ForwardedHubBusy(callErr); busy != nil {
		return api.ProjectFederationBody{}, busy
	}
	if result == nil {
		return api.ProjectFederationBody{}, NewFederationReplicaError(ErrFederationReplicaHubUnavailable, "replacement hub metadata request failed", "check the HTTPS catalog endpoint and retry")
	}
	response := result.HTTPResponse
	if response.StatusCode == http.StatusPreconditionRequired {
		return api.ProjectFederationBody{}, NewFederationReplicaError(ErrFederationReplicaCredentialConflict, "replacement hub requires signed requests", "Run kata federation signing configure --project-uid <local-project-uid> with --key-id and --key-env or --key-file, and --hub-url <new-https-base>, then retry.")
	}
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return api.ProjectFederationBody{}, NewFederationReplicaError(
			ErrFederationReplicaCredentialConflict,
			"replacement hub rejected the existing federation enrollment",
			"verify this catalog entry points to the same hub",
		)
	}
	if response.StatusCode == http.StatusNotFound {
		return api.ProjectFederationBody{}, NewFederationReplicaError(
			ErrFederationReplicaBindingConflict,
			"replacement hub does not contain the bound federation project",
			"verify this catalog entry points to the same hub",
		)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return api.ProjectFederationBody{}, NewFederationReplicaError(
			ErrFederationReplicaHubUnavailable,
			"replacement hub metadata request returned an error",
			"check the HTTPS catalog endpoint and retry",
		)
	}
	var metadata api.ProjectFederationBody
	if err := json.Unmarshal(result.Body, &metadata); err != nil {
		return api.ProjectFederationBody{}, NewFederationReplicaError(
			ErrFederationReplicaHubUnavailable,
			"replacement hub returned invalid federation metadata",
			"check the HTTPS catalog endpoint and retry",
		)
	}
	return metadata, nil
}

func configureFederationRebindRedirects(httpClient *http.Client, baseURL string) error {
	if httpClient == nil {
		return errors.New("cannot configure redirects on a nil HTTP client")
	}
	origin, err := httpurl.CanonicalHTTPOrigin(baseURL)
	if err != nil {
		return err
	}
	httpClient.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		requestOrigin, err := httpurl.CanonicalHTTPOrigin(request.URL.String())
		if err != nil || requestOrigin != origin {
			return errors.New("redirect crossed the configured HTTP origin")
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return nil
}
