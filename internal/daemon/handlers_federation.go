package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/federation/joincommand"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/shellquote"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	katauid "go.kenn.io/kata/internal/uid"
)

func requireLegacyFederationEnrollmentAuthority(ctx context.Context) error {
	principal, ok := PrincipalFromContext(ctx)
	if ok {
		switch principal.Kind {
		case PrincipalDBToken:
			if principal.TokenID > 0 {
				return api.NewError(http.StatusForbidden, "federation_enrollment_requires_relay",
					"database account tokens must use relay enrollments",
					"include relay configuration so the enrollment remains bound to this account token", nil)
			}
			return projectAccessDenied()
		case PrincipalHost:
			// The mounted host's operation middleware has already checked its
			// independent federation-administration grant and project scope.
			return nil
		case PrincipalBootstrap, PrincipalStaticToken:
			return nil
		default:
			return projectAccessDenied()
		}
	}
	if !projectOwnerAuthority(ctx) {
		return projectAccessDenied()
	}
	return nil
}

// directFederationEnrollmentActor separates owner credential administration
// from attributed writes. An account token must use a relay so revocation and
// expiry cannot leave an independent grant behind. Bootstrap chooses an
// existing account explicitly; historical unscoped tokens identify the account.
func directFederationEnrollmentActor(ctx context.Context, store db.Storage, requestedActor string) (string, error) {
	principal, _ := PrincipalFromContext(ctx)
	if principal.Kind == PrincipalBootstrap {
		actor := strings.TrimSpace(requestedActor)
		if err := db.ValidateTokenActor(actor); err != nil {
			return "", api.NewError(http.StatusBadRequest, "validation", "actor must name an existing hub account", "create an account token before enrolling this actor", nil)
		}
		tokens, err := store.ListAPITokens(ctx)
		if err != nil {
			return "", internalAPIError(err)
		}
		for _, token := range tokens {
			if token.Actor == actor && token.Scope == nil {
				return actor, nil
			}
		}
		return "", api.NewError(http.StatusBadRequest, "validation", "actor must name an existing hub account", "create an account token before enrolling this actor", nil)
	}
	// Preserve attributed-write errors such as actor_header_required before
	// checking whether this principal may administer legacy enrollments.
	actor, err := attributedActor(ctx, requestedActor)
	if err != nil {
		return "", err
	}
	if err := db.ValidateTokenActor(actor); err != nil {
		return "", api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
	}
	if err := requireLegacyFederationEnrollmentAuthority(ctx); err != nil {
		return "", err
	}
	return actor, nil
}

// requireEnrollmentActorProjectAccess rejects a project-scoped direct grant
// whose actor cannot see the project. Federation requests apply the same
// boundary, so such a grant could never be used, and rotating to it would
// revoke the spoke's working grant.
func requireEnrollmentActorProjectAccess(ctx context.Context, store db.Storage, projectID *int64, actor string) error {
	if projectID == nil {
		return nil
	}
	project, err := store.ProjectByID(ctx, *projectID)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		return internalAPIError(err)
	}
	allowed, err := store.AccessibleProjectUIDs(ctx, actor)
	if err != nil {
		return internalAPIError(err)
	}
	if !slices.Contains(allowed, project.UID) {
		return api.NewError(http.StatusBadRequest, "validation", "actor cannot access this project",
			"give the account access to the project before enrolling it", nil)
	}
	return nil
}

func rejectRelayCredentialOnLegacyEvents(principal federationPrincipal) error {
	if principal.RelayBindingUID == "" {
		return nil
	}
	return api.NewError(http.StatusForbidden, "relay_protocol_required",
		"negotiated relay credentials must use the relay transport endpoints", "", nil)
}

func registerFederationHandlers(humaAPI huma.API, cfg ServerConfig) {
	huma.Register(humaAPI, huma.Operation{OperationID: "searchFederationProject", Method: http.MethodGet, Path: "/api/v1/projects/{project_id}/federation/search"}, func(ctx context.Context, in *api.FederationSearchRequest) (*api.FederationSearchResponse, error) {
		ctx, principal, err := authorizeFederationRequest(ctx, cfg, in.Authorization, in.ProjectID, "pull", federationTransportOperation("searchFederationProject"))
		if err != nil {
			return nil, err
		}
		if err := rejectRelayCredentialOnLegacyEvents(principal); err != nil {
			return nil, err
		}
		if strings.TrimSpace(in.Query) == "" {
			return nil, api.NewError(400, "validation", "query parameter q must be non-empty", "", nil)
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 20
		}
		limit = min(limit, fetchCap)
		mode := "semantic"
		if in.Auto {
			mode = "auto"
		}
		res, err := hybridSearch(ctx, cfg.DB, cfg.VectorIndex, cfg.Embedder, hybridParams{ProjectID: in.ProjectID, Query: in.Query, ProbeLimit: limit, Requested: mode, Status: in.Status, Labels: in.Labels, ExcludeLabels: in.ExcludeLabels, EmbeddingProjectAllowed: cfg.EmbeddingProjectAllowed})
		if err != nil {
			if me, ok := errors.AsType[*modeError](err); ok {
				return nil, api.NewError(me.Status(), "unavailable", me.Error(), "", nil)
			}
			return nil, internalAPIError(err)
		}
		markEmbeddingUnavailable(&res, cfg.EmbeddingUnavailableReason, mode)
		out := &api.FederationSearchResponse{}
		out.Body.Hits = make([]api.FederationSearchHit, 0, len(res.Hits))
		for _, hit := range res.Hits {
			out.Body.Hits = append(out.Body.Hits, api.FederationSearchHit{Issue: hit.Issue, Score: hit.Score, WebURL: issueWebURL(cfg, hit.Issue.UID), MatchedIn: hit.MatchedIn})
		}
		out.Body.Mode = string(res.Mode)
		out.Body.DegradedReason = res.DegradedReason
		if mode == "auto" && res.Mode == modeLexical && !res.Degraded {
			out.Body.DegradedReason = "semantic search is unavailable; results are keyword-only"
		}
		out.Body.Bounded = res.DegradedReason == filterCeilingReason
		return out, nil
	})
	registerFederationSigningHandlers(humaAPI, cfg)
	registerRelayHandlers(humaAPI, cfg)
	registerFederationBridgeConnect(humaAPI, cfg)
	registerFederationBridgeStatus(humaAPI, cfg)
	registerFederationBridgeDisconnect(humaAPI, cfg)
	registerFederationRootKeyRepin(humaAPI, cfg)
	huma.Register(humaAPI, huma.Operation{
		OperationID: "enableProjectFederation",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/federation/enable",
	}, func(ctx context.Context, in *api.EnableProjectFederationRequest) (*api.ProjectFederationResponse, error) {
		requestedActor := in.Body.Actor
		if requestedActor == "" {
			requestedActor = "federation"
		}
		actor, err := attributedActor(ctx, requestedActor)
		if err != nil {
			principal, _ := PrincipalFromContext(ctx)
			if principal.Kind == PrincipalBootstrap {
				body, metadataErr := enabledHubFederationBody(ctx, cfg.DB, in.ProjectID)
				if metadataErr == nil {
					return &api.ProjectFederationResponse{Body: body}, nil
				}
				if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
					return nil, err
				}
				// Only a missing binding can be fixed by an account-token enable;
				// it leaves disabled hubs and spoke bindings unchanged.
				if failure, ok := errors.AsType[*api.APIError](metadataErr); !ok || failure.Code != "federation_not_found" {
					return nil, metadataErr
				}
				return nil, api.NewError(http.StatusForbidden, "bootstrap_token_write_forbidden",
					"bootstrap token cannot perform attributed writes; use a user token",
					"enable federation on the hub with an account token first: kata federation enable", nil)
			}
			return nil, err
		}
		if _, err := cfg.DB.EnableProjectFederation(ctx, in.ProjectID, actor); err != nil {
			return nil, federationError(err)
		}
		body, err := projectFederationBody(ctx, cfg.DB, in.ProjectID)
		if err != nil {
			return nil, err
		}
		return &api.ProjectFederationResponse{Body: body}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "getProjectFederation",
		Method:      "GET",
		Path:        "/api/v1/projects/{project_id}/federation",
	}, func(ctx context.Context, in *api.ProjectFederationRequest) (*api.ProjectFederationResponse, error) {
		body, err := projectFederationBody(ctx, cfg.DB, in.ProjectID)
		if err != nil {
			return nil, err
		}
		if in.RelayProtocolVersion != 0 {
			if err := cfg.DB.CheckRelayProjectLinks(ctx, in.ProjectID); err != nil {
				return nil, relayProjectLinksCheckError(err)
			}
			body.RelayLinksChecked = true
		}
		return &api.ProjectFederationResponse{Body: body}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "getFederationStatus",
		Method:      "GET",
		Path:        "/api/v1/federation/status",
	}, func(ctx context.Context, in *api.FederationStatusRequest) (*api.FederationStatusResponse, error) {
		body, err := federationStatusBody(ctx, cfg.DB, cfg.federationCredentialStore(), cfg.FederationConfigProjectStatus, nil, includeContains(in.Include, "archived"))
		if err != nil {
			return nil, err
		}
		if err := addFederationEmbeddingStatus(ctx, cfg, &body); err != nil {
			return nil, err
		}
		if err := addFederationRootSigningStatus(ctx, cfg, &body); err != nil {
			return nil, err
		}
		if err := addFederationRelayCapacityStatus(ctx, cfg, &body); err != nil {
			return nil, err
		}
		addFederationSyncRetryStatus(ctx, cfg, body.Statuses)
		return &api.FederationStatusResponse{Body: body}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "getProjectFederationStatus",
		Method:      "GET",
		Path:        "/api/v1/projects/{project_id}/federation/status",
	}, func(ctx context.Context, in *api.ProjectFederationStatusRequest) (*api.FederationStatusResponse, error) {
		body, err := federationStatusBody(ctx, cfg.DB, cfg.federationCredentialStore(), cfg.FederationConfigProjectStatus, &in.ProjectID, false)
		if err != nil {
			return nil, err
		}
		if err := addFederationEmbeddingStatus(ctx, cfg, &body); err != nil {
			return nil, err
		}
		if err := addFederationRootSigningStatus(ctx, cfg, &body); err != nil {
			return nil, err
		}
		if err := finishFederationProjectStatus(ctx, cfg, &body, in.Compact, in.OmitErrors); err != nil {
			return nil, err
		}
		return &api.FederationStatusResponse{Body: body}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "skipFederationQuarantine",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/federation/quarantine/{quarantine_id}/skip",
	}, func(ctx context.Context, in *api.SkipFederationQuarantineRequest) (*api.SkipFederationQuarantineResponse, error) {
		actor, err := attributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		if err := validateExactConfirm(in.Confirm, fmt.Sprintf("SKIP FEDERATION BATCH %d", in.QuarantineID)); err != nil {
			return nil, err
		}
		q, err := cfg.DB.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{
			ID:        in.QuarantineID,
			ProjectID: in.ProjectID,
			Actor:     actor,
			Reason:    in.Body.Reason,
			Now:       time.Now().UTC(),
		})
		if errors.Is(err, db.ErrNotFound) {
			return nil, api.NewError(http.StatusNotFound, "federation_quarantine_not_found", "federation quarantine not found", "", nil)
		}
		if errors.Is(err, db.ErrRelayQuarantineSkipUnsupported) {
			return nil, api.NewError(http.StatusConflict, "federation_quarantine_skip_unsupported",
				"relay quarantine requires retry after compatible recovery; skip is unsupported", "", nil)
		}
		if err != nil {
			return nil, internalAPIError(err)
		}
		return &api.SkipFederationQuarantineResponse{Body: federationQuarantineSummary(q)}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "retryFederationQuarantine",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/federation/quarantine/{quarantine_id}/retry",
	}, func(ctx context.Context, in *api.RetryFederationQuarantineRequest) (*api.RetryFederationQuarantineResponse, error) {
		actor, err := attributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		if err := validateExactConfirm(in.Confirm, fmt.Sprintf("RETRY FEDERATION BATCH %d", in.QuarantineID)); err != nil {
			return nil, err
		}
		q, err := cfg.DB.RetryFederationQuarantine(ctx, db.RetryFederationQuarantineParams{
			ID:        in.QuarantineID,
			ProjectID: in.ProjectID,
			Actor:     actor,
			Reason:    in.Body.Reason,
			Now:       time.Now().UTC(),
		})
		if errors.Is(err, db.ErrNotFound) {
			return nil, api.NewError(http.StatusNotFound, "federation_quarantine_not_found", "federation quarantine not found", "", nil)
		}
		if errors.Is(err, db.ErrFederationQuarantineRetryUnsupportedDirection) {
			return nil, api.NewError(http.StatusConflict, "federation_quarantine_retry_unsupported",
				"legacy federation quarantine retry only supports push quarantines", "", nil)
		}
		if err != nil {
			return nil, internalAPIError(err)
		}
		return &api.RetryFederationQuarantineResponse{Body: federationQuarantineSummary(q)}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "getFederationProjectMetadata",
		Method:      "GET",
		Path:        "/api/v1/projects/{project_id}/federation/metadata",
	}, func(ctx context.Context, in *api.FederationProjectMetadataRequest) (*api.ProjectFederationResponse, error) {
		var err error
		var principal federationPrincipal
		ctx, principal, err = authorizeFederationRequestForCapabilities(ctx, cfg, in.Authorization, in.ProjectID, []string{"pull", "push"},
			federationTransportOperation("getFederationProjectMetadata"))
		if err != nil {
			return nil, err
		}
		if principal.RelayProtocolVersion == db.RelayProtocolVersion {
			body, err := buildProjectFederationBody(ctx, cfg.DB, in.ProjectID, false)
			if err != nil {
				return nil, err
			}
			handshake, err := relayHandshake(ctx, cfg.DB, cfg.RootSigning, in.ProjectID, principal.SpokeInstanceUID, principal.RelayServeDownstream)
			if err != nil {
				return nil, err
			}
			handshake.BindingUID = principal.RelayBindingUID
			handshake.ResetEpoch = principal.RelayResetEpoch
			handshake.ResetRequired, err = relayEnrollmentNeedsReset(ctx, cfg.DB, handshake.BindingUID)
			if err != nil {
				return nil, relayTransportError(err)
			}
			pendingArtifacts, err := cfg.DB.PendingRelayDeliveries(ctx, principal.RelayBindingUID, db.RelayStreamArtifact, 1)
			if err != nil {
				return nil, relayTransportError(err)
			}
			handshake.PendingArtifactOffers = len(pendingArtifacts) > 0
			body.Relay = handshake
			return &api.ProjectFederationResponse{Body: body, EventFeatures: db.SupportedEventFeatures}, nil
		}
		result, err := cfg.DB.ReadFederation(ctx, db.FederationReadParams{ProjectID: in.ProjectID, Features: in.EventFeatures, Metadata: true})
		if err != nil {
			return nil, federationFeatureError(err)
		}
		body := api.ProjectFederationBody{NativeCronWrites: result.Binding.Role == db.FederationRoleHub && result.Binding.Enabled, ProjectID: result.Project.ID, ProjectUID: result.Project.UID, ProjectName: result.Project.Name, ReplayHorizonEventID: result.Binding.ReplayHorizonEventID, BaselineThroughEventID: result.BaselineThroughEventID}
		return &api.ProjectFederationResponse{Body: body, EventFeatures: db.SupportedEventFeatures, RequiredEventFeatures: result.RequiredFeatures}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "createFederationEnrollment",
		Method:      "POST",
		Path:        "/api/v1/federation/enrollments",
		Summary:     "Create a federation enrollment",
		Description: "Creates a hub-side transport grant. When signing is required, the join command uses the configured external URL and ignores hub_url. Database account tokens must include relay configuration so the grant remains bound to the account credential; legacy grants require daemon-owner authorization. In identity mode, bootstrap credentials require actor to name an existing hub account with an unscoped API token, including expired or revoked tokens. The actor must be able to see a project-scoped grant's project. Direct grants remain valid after account tokens expire or are revoked. When the request includes a caller-supplied token, an exact retry returns the same active enrollment; reusing that token for different attributes or after enrollment revocation returns 409.",
	}, func(ctx context.Context, in *api.CreateFederationEnrollmentRequest) (*api.CreateFederationEnrollmentResponse, error) {
		if in.Body.Relay != nil {
			return createRelayEnrollment(ctx, cfg, in)
		}
		if !katauid.Valid(in.Body.SpokeInstanceUID) {
			return nil, api.NewError(http.StatusBadRequest, "validation", "spoke_instance_uid must be a valid instance UID", "", nil)
		}
		if _, err := db.CanonicalFederationCapabilities(in.Body.Capabilities); err != nil {
			return nil, api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
		}
		if in.Body.AllowAdoptionSnapshotAuthors && in.Body.ProjectID == nil {
			return nil, api.NewError(http.StatusBadRequest, "validation",
				"allow_adoption_snapshot_authors requires project_id", "", nil)
		}
		if in.Body.ProjectID == nil && !projectOwnerAuthority(ctx) {
			return nil, projectAccessDenied()
		}
		var projectIDs []int64
		if in.Body.ProjectID != nil {
			if *in.Body.ProjectID <= 0 {
				return nil, api.NewError(http.StatusBadRequest, "validation",
					"project_id must be a positive integer", "", nil)
			}
			projectIDs = []int64{*in.Body.ProjectID}
		}
		var err error
		// A name belongs to the instance across every project, so naming
		// also requires a global host decision for a project-scoped grant.
		ctx, err = authorizeHostProjectScope(ctx, projectIDs, nil, in.Body.ProjectID == nil || in.Body.SpokeName != "")
		if err != nil {
			return nil, err
		}
		actor, err := directFederationEnrollmentActor(ctx, cfg.DB, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		if err := requireEnrollmentActorProjectAccess(ctx, cfg.DB, in.Body.ProjectID, actor); err != nil {
			return nil, err
		}
		hubURL := in.Body.HubURL
		allowInsecure := in.Body.AllowInsecure
		signingTemplate := cfg.FederationSigningRequired && cfg.FederationSigning != nil
		if signingTemplate {
			hubURL = cfg.FederationSigning.Base()
			allowInsecure = false
		} else if hubURL != "" {
			baseURL, err := httpurl.CanonicalHTTPBaseURL(hubURL)
			if err != nil {
				return nil, api.NewError(http.StatusBadRequest, "validation", "hub_url must be an HTTP(S) base URL allowed by transport policy", "", nil)
			}
			policy := config.BearerPolicy{AllowInsecurePlaintext: allowInsecure}
			if _, err := policy.OriginForBaseURL(baseURL); err != nil {
				return nil, api.NewError(http.StatusBadRequest, "validation", "hub_url requires HTTPS or allow_insecure=true for non-loopback HTTP", "", nil)
			}
			hubURL = baseURL
			allowInsecure, _ = httpurl.EffectiveHTTPAllowInsecure(hubURL, allowInsecure)
		}
		// Resolve all response metadata before issuing a durable credential.
		var join *api.FederationJoinInstructions
		if in.Body.ProjectID != nil {
			metadata, err := enabledHubFederationBody(ctx, cfg.DB, *in.Body.ProjectID)
			var metadataErr *api.APIError
			optionalMetadataUnavailable := in.Body.HubURL == "" && errors.As(err, &metadataErr) &&
				(metadataErr.Code == "federation_not_found" || metadataErr.Code == "federation_not_enabled")
			if err != nil && !optionalMetadataUnavailable {
				return nil, err
			}
			// Legacy callers omitting hub_url may issue a grant before enabling the hub.
			// They receive no join instructions until an enabled hub is available.
			if err == nil {
				join = &api.FederationJoinInstructions{
					HubURL: hubURL, HubProjectID: metadata.ProjectID, HubProjectUID: metadata.ProjectUID,
					ProjectName: metadata.ProjectName, BaselineThroughEventID: metadata.BaselineThroughEventID,
					ReplayHorizonEventID: metadata.ReplayHorizonEventID, AllowInsecure: allowInsecure,
					AdoptExisting: in.Body.AllowAdoptionSnapshotAuthors,
				}
			}
		}
		created, err := cfg.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        in.Body.Token,
			SpokeInstanceUID:             in.Body.SpokeInstanceUID,
			SpokeName:                    in.Body.SpokeName,
			ProjectID:                    in.Body.ProjectID,
			Capabilities:                 in.Body.Capabilities,
			Actor:                        actor,
			AllowAdoptionSnapshotAuthors: in.Body.AllowAdoptionSnapshotAuthors,
		})
		if err := federationSpokeNameAPIError(err); err != nil {
			return nil, err
		}
		if errors.Is(err, db.ErrFederationEnrollmentTokenConflict) {
			return nil, api.NewError(http.StatusConflict, "federation_enrollment_token_conflict",
				"federation enrollment token conflicts with an existing enrollment", "", nil)
		}
		if err != nil {
			return nil, internalAPIError(err)
		}
		out := federationEnrollmentToOut(created.Enrollment, created.Token)
		out.SpokeName = federationSpokeNameForCredentialResponse(ctx, cfg.DB, created.Enrollment.SpokeInstanceUID)
		if join != nil {
			join.Token, join.Actor, join.Capabilities = created.Token, created.Enrollment.Actor, created.Enrollment.Capabilities
			join.PushEnabled = slices.Contains(strings.Split(created.Enrollment.Capabilities, ","), "push")
			join.JoinCommand = joincommand.Build(*join, signingTemplate)
			out.Join = join
		}
		return &api.CreateFederationEnrollmentResponse{Body: out}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "rotateFederationEnrollment",
		Method:      "POST",
		Path:        "/api/v1/federation/enrollments/actions/rotate",
		Summary:     "Rotate a federation enrollment",
		Description: "Transactionally revokes active project-scoped grants for the spoke and installs the caller-supplied replacement token. Database account tokens cannot rotate legacy grants; use relay enrollment credentials so issuer expiry and revocation remain enforced. In identity mode, bootstrap credentials require actor to name an existing hub account with an unscoped API token, including expired or revoked tokens. The actor must be able to see a project-scoped grant's project. Direct grants remain valid after account tokens expire or are revoked. After canonical capability normalization and actor resolution, an exact replay with the same replacement token, spoke instance, project, canonical capabilities, resolved actor, and adoption policy returns the same active enrollment. An attribute mismatch or revoked replacement enrollment returns 409 with code federation_enrollment_token_conflict.",
	}, func(ctx context.Context, in *api.RotateFederationEnrollmentRequest) (*api.RotateFederationEnrollmentResponse, error) {
		if !katauid.Valid(in.Body.SpokeInstanceUID) {
			return nil, api.NewError(http.StatusBadRequest, "validation", "spoke_instance_uid must be a valid instance UID", "", nil)
		}
		if _, err := db.CanonicalFederationCapabilities(in.Body.Capabilities); err != nil {
			return nil, api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
		}
		if in.Body.ProjectID <= 0 {
			return nil, api.NewError(http.StatusBadRequest, "validation",
				"project_id must be a positive integer", "", nil)
		}
		if in.Body.Token == "" {
			return nil, api.NewError(http.StatusBadRequest, "validation",
				"replacement token is required", "", nil)
		}
		var err error
		ctx, err = authorizeHostProjectScope(ctx, []int64{in.Body.ProjectID}, nil, false)
		if err != nil {
			return nil, err
		}
		actor, err := directFederationEnrollmentActor(ctx, cfg.DB, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		projectID := in.Body.ProjectID
		if err := requireEnrollmentActorProjectAccess(ctx, cfg.DB, &projectID, actor); err != nil {
			return nil, err
		}
		created, err := cfg.DB.RotateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        in.Body.Token,
			SpokeInstanceUID:             in.Body.SpokeInstanceUID,
			ProjectID:                    &projectID,
			Capabilities:                 in.Body.Capabilities,
			Actor:                        strings.TrimSpace(actor),
			AllowAdoptionSnapshotAuthors: in.Body.AllowAdoptionSnapshotAuthors,
		})
		if errors.Is(err, db.ErrFederationEnrollmentTokenConflict) {
			return nil, api.NewError(http.StatusConflict, "federation_enrollment_token_conflict",
				"federation enrollment token conflicts with an existing enrollment", "", nil)
		}
		if err != nil {
			return nil, internalAPIError(err)
		}
		out := federationEnrollmentToOut(created.Enrollment, created.Token)
		out.SpokeName = federationSpokeNameForCredentialResponse(ctx, cfg.DB, created.Enrollment.SpokeInstanceUID)
		return &api.RotateFederationEnrollmentResponse{Body: out}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "listFederationEnrollments",
		Method:      "GET",
		Path:        "/api/v1/federation/enrollments",
	}, func(ctx context.Context, _ *api.ListFederationEnrollmentsRequest) (*api.ListFederationEnrollmentsResponse, error) {
		enrollments, err := cfg.DB.ListFederationEnrollments(ctx)
		if err != nil {
			return nil, internalAPIError(err)
		}
		names, err := cfg.DB.ListFederationSpokeNames(ctx)
		if err != nil {
			return nil, internalAPIError(err)
		}
		out := make([]api.FederationEnrollmentOut, 0, len(enrollments))
		for _, enrollment := range enrollments {
			row := federationEnrollmentToOut(enrollment, "")
			row.SpokeName = names[enrollment.SpokeInstanceUID]
			out = append(out, row)
		}
		return &api.ListFederationEnrollmentsResponse{
			Body: api.ListFederationEnrollmentsBody{Enrollments: out},
		}, nil
	})

	spokeNamePath := "/api/v1/federation/enrollments/spokes/{spoke_instance_uid}/name"
	huma.Register(humaAPI, huma.Operation{
		OperationID: "setFederationSpokeName", Method: http.MethodPut, Path: spokeNamePath,
		Summary: "Set an enrolled spoke's hub-local name",
	}, func(ctx context.Context, in *api.SetFederationSpokeNameRequest) (*api.SetFederationSpokeNameResponse, error) {
		if err := setFederationSpokeName(ctx, cfg.DB, in.SpokeInstanceUID, in.Body.Name); err != nil {
			return nil, err
		}
		return &api.SetFederationSpokeNameResponse{Body: api.FederationSpokeNameOut{SpokeInstanceUID: in.SpokeInstanceUID, SpokeName: in.Body.Name}}, nil
	})
	huma.Register(humaAPI, huma.Operation{
		OperationID: "clearFederationSpokeName", Method: http.MethodDelete, Path: spokeNamePath,
		Summary: "Clear an enrolled spoke's hub-local name",
	}, func(ctx context.Context, in *api.ClearFederationSpokeNameRequest) (*api.SetFederationSpokeNameResponse, error) {
		if err := setFederationSpokeName(ctx, cfg.DB, in.SpokeInstanceUID, ""); err != nil {
			return nil, err
		}
		return &api.SetFederationSpokeNameResponse{Body: api.FederationSpokeNameOut{SpokeInstanceUID: in.SpokeInstanceUID}}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "revokeFederationEnrollment",
		Method:      "POST",
		Path:        "/api/v1/federation/enrollments/{enrollment_id}/revoke",
	}, func(ctx context.Context, in *api.RevokeFederationEnrollmentRequest) (*api.RevokeFederationEnrollmentResponse, error) {
		if err := cfg.DB.RevokeFederationEnrollment(ctx, in.EnrollmentID); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return nil, api.NewError(http.StatusNotFound, "federation_enrollment_not_found", "federation enrollment not found", "", nil)
			}
			return nil, internalAPIError(err)
		}
		return &api.RevokeFederationEnrollmentResponse{
			Body: api.RevokeFederationEnrollmentBody{ID: in.EnrollmentID, Revoked: true},
		}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "createFederationReplica",
		Method:      "POST",
		Path:        "/api/v1/federation/replicas",
	}, func(ctx context.Context, in *api.CreateFederationReplicaRequest) (*api.CreateFederationReplicaResponse, error) {
		var signing *signingpolicy.Source
		if in.Body.SigningKeyID != "" || in.Body.SigningKeyFile != "" || in.Body.SigningKeyEnv != "" {
			if err := requireSigningSourceAuthority(ctx); err != nil {
				return nil, err
			}
			canonical, err := httpurl.CanonicalHTTPBaseURL(in.Body.HubURL)
			if err != nil {
				return nil, api.NewError(400, "validation", "invalid signing hub URL", "", nil)
			}
			source := signingpolicy.Source{KeyID: in.Body.SigningKeyID, KeyFile: in.Body.SigningKeyFile, KeyEnv: in.Body.SigningKeyEnv, HubURL: canonical}
			if err := signingpolicy.ValidatePolicy(source.HubURL, []signingpolicy.Key{{Source: source, EnrollmentID: 1}}); err != nil {
				return nil, api.NewError(400, "validation", "invalid or unavailable federation signing source", "", nil)
			}
			signing = &source
		}

		actor := actorFor(ctx, in.Body.Actor)
		if err := db.ValidateTokenActor(actor); err != nil {
			return nil, api.NewError(400, "validation", err.Error(), "", nil)
		}
		result, err := EnsureFederationReplica(
			ctx,
			cfg.DB,
			cfg.federationCredentialStore(),
			cfg.FederationWake,
			EnsureFederationReplicaParams{
				HubClientFactory:     cfg.FederationHubClient,
				HubURL:               in.Body.HubURL,
				HubProjectID:         in.Body.HubProjectID,
				HubProjectUID:        in.Body.HubProjectUID,
				ProjectName:          in.Body.ProjectName,
				ReplayHorizonEventID: in.Body.ReplayHorizonEventID,
				Credential: config.FederationCredential{
					Signing:       signing,
					HubURL:        in.Body.HubURL,
					HubProjectID:  in.Body.HubProjectID,
					Token:         in.Body.Token,
					Capabilities:  in.Body.Capabilities,
					Actor:         strings.TrimSpace(actor),
					AllowInsecure: in.Body.AllowInsecure,
				},
				PushEnabled:   in.Body.PushEnabled,
				AdoptExisting: in.Body.AdoptExisting,
				ProjectEventSink: func(event db.Event) {
					deliverProjectMutation(cfg, &event)
				},
				ProjectResetSink: cfg.Publish().Reset,
			},
		)
		if result.CreatedEvent != nil {
			recordProjectAccessCatalogMutation(ctx, result.Project.UID)
		}
		if err != nil {
			return nil, federationReplicaAPIError(err)
		}
		return &api.CreateFederationReplicaResponse{Body: api.CreateFederationReplicaResponseBody{
			Project:               dbProjectToOut(result.Project),
			Binding:               federationBindingToOut(result.Binding),
			Adopted:               result.Adopted,
			AdoptionSnapshotCount: result.AdoptionSnapshotCount,
		}}, nil
	})

	if !cfg.DisableFederationRebind {
		huma.Register(humaAPI, huma.Operation{
			OperationID: "rebindFederationReplica",
			Method:      "POST",
			Path:        "/api/v1/federation/replicas/{project_id}/actions/rebind",
		}, func(ctx context.Context, in *api.RebindFederationReplicaRequest) (*api.RebindFederationReplicaResponse, error) {
			if in.ProjectID <= 0 {
				return nil, api.NewError(http.StatusBadRequest, "validation", "project_id must be a positive integer", "", nil)
			}
			catalog, err := federationRebindCatalogByName(cfg.FederationCatalog, in.Body.HubCatalog)
			if err != nil {
				return nil, err
			}
			result, err := RebindFederationReplica(
				ctx,
				cfg.DB,
				cfg.federationCredentialStore(),
				RebindFederationReplicaParams{
					ProjectID:     in.ProjectID,
					HubCatalog:    catalog,
					FetchMetadata: cfg.FederationRebindFetchMetadata,
				},
			)
			if err != nil {
				return nil, federationReplicaAPIError(err)
			}
			oldOrigin, err := httpurl.CanonicalHTTPOrigin(result.PreviousHubURL)
			if err != nil {
				return nil, internalAPIError(fmt.Errorf("canonicalize previous federation origin: %w", err))
			}
			newOrigin, err := httpurl.CanonicalHTTPOrigin(result.Binding.HubURL)
			if err != nil {
				return nil, internalAPIError(fmt.Errorf("canonicalize rebound federation origin: %w", err))
			}
			if cfg.FederationWake != nil {
				cfg.FederationWake()
			}
			return &api.RebindFederationReplicaResponse{Body: api.RebindFederationReplicaResponseBody{
				Project: api.FederationRebindProjectOut{
					ID: result.Project.ID, UID: result.Project.UID, Name: result.Project.Name,
				},
				OldOrigin: oldOrigin,
				NewOrigin: newOrigin,
				State:     string(result.State),
			}}, nil
		})
	}

	huma.Register(humaAPI, huma.Operation{
		OperationID: "leaveFederationReplica",
		Method:      "POST",
		Path:        "/api/v1/federation/replicas/{project_id}/actions/leave",
	}, func(ctx context.Context, in *api.LeaveFederationReplicaRequest) (*api.LeaveFederationReplicaResponse, error) {
		if in.ProjectID <= 0 {
			return nil, api.NewError(http.StatusBadRequest, "validation", "project_id must be a positive integer", "", nil)
		}
		disposition := strings.TrimSpace(in.Body.Disposition)
		if disposition == "" {
			disposition = "detach"
		}
		if disposition != "detach" && disposition != "archive" {
			return nil, api.NewError(http.StatusBadRequest, "validation", `disposition must be "detach" or "archive"`, "", nil)
		}
		if disposition == "archive" && !projectOwnerAuthority(ctx) {
			if hostAccessGoverns(ctx) {
				authorizedContext, authErr := authorizeAdditionalHostOperation(ctx, "removeProject")
				if authErr != nil {
					return nil, authErr
				}
				ctx = authorizedContext
			} else if err := requireFederatedProjectForArchiveLeave(ctx, cfg.DB, in.ProjectID); err != nil {
				return nil, err
			}
		}
		actor, err := attributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		preparationID := strings.TrimSpace(in.Body.PreparationID)
		if in.Body.Abort {
			if in.Body.Preflight || in.Body.Prepare {
				return nil, api.NewError(http.StatusBadRequest, "validation",
					"abort cannot be combined with preflight or prepare", "", nil)
			}
			if preparationID == "" {
				return nil, api.NewError(http.StatusBadRequest, "validation",
					"abort requires the preparation_id that prepare returned", "", nil)
			}
			return abortFederationReplicaLeave(ctx, cfg, in.ProjectID, disposition, preparationID)
		}
		if preparationID != "" && !in.Body.Prepare {
			return nil, api.NewError(http.StatusBadRequest, "validation",
				"preparation_id is accepted only with prepare or abort", "", nil)
		}
		// Refuse a non-spoke before any teardown so an archive-leave on a hub
		// project does not archive it and then fail to detach. A project with no
		// binding is the idempotent resume case and is allowed (RemoveProject and
		// LeaveFederationReplica below handle existence and the standalone path).
		if binding, bErr := cfg.DB.FederationBindingByProject(ctx, in.ProjectID); bErr == nil {
			if binding.Role != db.FederationRoleSpoke {
				return nil, api.NewError(http.StatusConflict, "not_a_spoke", "federation binding is not a spoke", "", nil)
			}
			managed, managedAvailable := cfg.federationCredentialStore().(config.FederationManagedCredentialStore)
			skipLifecycle := in.Body.Prepare && managedAvailable && binding.RelayConfig == nil
			if !in.Body.Preflight && !in.Body.Prepare && disposition == "detach" && managedAvailable && binding.RelayConfig == nil {
				project, err := cfg.DB.ProjectByID(ctx, in.ProjectID)
				if err != nil {
					return nil, internalAPIError(err)
				}
				saved, found, err := config.FindProjectManagedCredential(ctx, managed, project.UID, project.Name)
				if err != nil {
					return nil, federationReplicaAPIError(err)
				}
				skipLifecycle = found && saved.Credential.Provider != nil
			}
			if lifecycle, ok := cfg.DB.(db.RelayLifecycleStore); ok && !skipLifecycle {
				if err := validateFederationLeaveDisposition(ctx, lifecycle, in.ProjectID, disposition == "detach"); err != nil {
					ended := false
					if disposition == "detach" {
						project, projectErr := cfg.DB.ProjectByID(ctx, in.ProjectID)
						if projectErr == nil {
							_, ended, err = providerAccessEnded(ctx, cfg.DB, managed, project, err)
						}
					}
					if !ended {
						return nil, federationRelayLeaveAPIError(ctx, cfg.DB, binding, err)
					}
				}
			} else if binding.RelayConfig != nil {
				return nil, api.NewError(http.StatusConflict, "federation_lifecycle_unavailable", "relay lifecycle preflight is unavailable", "", nil)
			}
		} else if !errors.Is(bErr, db.ErrNotFound) {
			return nil, internalAPIError(bErr)
		}

		if in.Body.Preflight && in.Body.Prepare {
			return nil, api.NewError(
				http.StatusBadRequest,
				"validation",
				"preflight and prepare cannot both be true",
				"",
				nil,
			)
		}
		if in.Body.Preflight || in.Body.Prepare {
			// Both phases surface what the real call would refuse, most
			// importantly an archive's open-issue refusal. Preflight is
			// read-only; prepare then durably blocks config reconciliation and
			// drains earlier hub operations before the irreversible hub revoke.
			// The authoritative archive check stays in RemoveProject below.
			project, err := cfg.DB.ProjectByID(ctx, in.ProjectID)
			switch {
			case errors.Is(err, db.ErrNotFound):
				return nil, api.NewError(http.StatusNotFound, "project_not_found", "project not found", "", nil)
			case err != nil:
				return nil, internalAPIError(err)
			}
			// Mirror RemoveProject's refusal for a live archive target; an
			// already-archived project passes (the real call resumes).
			if disposition == "archive" && project.DeletedAt == nil && !in.Body.Force {
				openIssues, err := cfg.DB.CountOpenIssues(ctx, in.ProjectID)
				if err != nil {
					return nil, internalAPIError(err)
				}
				if openIssues > 0 {
					return nil, api.NewError(http.StatusConflict, "project_has_open_issues", "project has open issues",
						"close the open issues first, or pass --force",
						map[string]any{"open_issues": openIssues})
				}
			}
			body := api.LeaveFederationReplicaResultBody{
				Disposition: disposition,
				Project:     dbProjectToOut(project),
			}
			managed, ok := cfg.federationCredentialStore().(config.FederationManagedCredentialStore)
			if ok {
				var (
					match   config.FederationManagedCredentialReservation
					found   bool
					findErr error
				)
				if in.Body.Prepare {
					prepared, prepareErr := prepareFederationReplicaLeave(ctx, cfg.DB, managed, project, preparationID, disposition == "detach")
					match = prepared.ManagedReservation
					found = prepared.ManagedReservationFound
					findErr = prepareErr
					body.PreparationID = prepared.PreparationID
				} else {
					match, found, findErr = config.FindProjectManagedCredential(ctx, managed, project.UID, project.Name)
				}
				switch {
				case errors.Is(findErr, config.ErrFederationCredentialConflict):
					return nil, api.NewError(
						http.StatusConflict,
						"federation_credential_conflict",
						"managed federation credential cleanup is blocked by conflicting reservations",
						"resolve the conflicting credentials, then retry leave",
						nil,
					)
				case findErr != nil:
					return nil, federationReplicaAPIError(findErr)
				case found:
					body.PendingEnrollment = &api.PendingFederationEnrollmentCleanup{
						ProviderManaged: match.Credential.Provider != nil,
						HubURL:          match.Credential.HubURL,
						HubProjectID:    match.Credential.HubProjectID,
						HubProjectUID:   match.ProjectUID,
						AllowInsecure:   match.Credential.AllowInsecure,
					}
				}
			}
			return &api.LeaveFederationReplicaResponse{Body: body}, nil
		}

		body := api.LeaveFederationReplicaResultBody{Disposition: disposition}
		// Archive FIRST when requested. RemoveProject's own transaction is the
		// authoritative open-issue check, so a refused archive never tears down
		// federation — there is no external-preflight TOCTOU and no
		// "detached-but-not-archived" partial state. Only a committed archive —
		// from this call or a prior partial leave — proceeds to the detach
		// below.
		if disposition == "archive" {
			project, evt, err := cfg.DB.RemoveProject(ctx, db.RemoveProjectParams{
				ProjectID: in.ProjectID, Actor: actor, Force: in.Body.Force, SkipFederationRelay: true,
			})
			var openErr *db.ProjectHasOpenIssuesError
			switch {
			case errors.Is(err, db.ErrNotFound):
				return nil, api.NewError(http.StatusNotFound, "project_not_found", "project not found", "", nil)
			case errors.As(err, &openErr):
				return nil, api.NewError(http.StatusConflict, "project_has_open_issues", "project has open issues",
					"close the open issues first, or pass --force",
					map[string]any{"open_issues": openErr.OpenIssues})
			case errors.Is(err, db.ErrProjectAlreadyArchived):
				// Idempotent resume: a prior archive-leave committed the archive
				// but failed before the detach or credential cleanup below.
				// Refusing here would strand that state forever, so keep going;
				// Archived stays false because this call archived nothing, and
				// the project fill below uses ProjectByID, which includes
				// archived rows.
			case err != nil:
				return nil, federationReplicaAPIError(err)
			default:
				cfg.Publish().Event(project.ID, *evt)
				body.Project = dbProjectToOut(project)
				body.Archived = true
			}
		}

		if managed, ok := cfg.federationCredentialStore().(config.FederationManagedCredentialStore); ok {
			project, err := cfg.DB.ProjectByID(ctx, in.ProjectID)
			if errors.Is(err, db.ErrNotFound) {
				return nil, api.NewError(http.StatusNotFound, "project_not_found", "project not found", "", nil)
			}
			if err != nil {
				return nil, internalAPIError(err)
			}
			match, found, err := config.FindProjectManagedCredential(ctx, managed, project.UID, project.Name)
			if err != nil {
				return nil, internalAPIError(err)
			}
			if found && match.Credential.Provider != nil {
				if _, err := releaseFederationProvider(ctx, cfg.DB, managed, project, match.Credential.Provider.RequestID); err != nil {
					if errors.Is(err, db.ErrFederationResetBlockedByPendingPush) || errors.Is(err, db.ErrFederationResetBlockedByDownstream) {
						return nil, federationReplicaAPIError(err)
					}
					return nil, api.NewError(http.StatusServiceUnavailable, "federation_cleanup_pending",
						"provider connection cleanup is pending",
						"retry kata federation leave when the credential provider is available; the saved request is retained", nil)
				}
			}
		}
		res, err := LeaveFederationReplica(
			ctx,
			cfg.DB,
			cfg.federationCredentialStore(),
			cfg.FederationWake,
			in.ProjectID,
		)
		switch {
		case errors.Is(err, db.ErrNotFound):
			return nil, api.NewError(http.StatusNotFound, "project_not_found", "project not found", "", nil)
		case errors.Is(err, db.ErrFederationNotSpoke):
			return nil, api.NewError(http.StatusConflict, "not_a_spoke", "federation binding is not a spoke", "", nil)
		case errors.Is(err, ErrFederationReplicaCredentialConflict),
			errors.Is(err, config.ErrFederationCredentialConflict):
			return nil, api.NewError(
				http.StatusConflict,
				"federation_credential_conflict",
				"federation credential changed during leave",
				"resolve the credential conflict in credentials.toml, then retry kata federation leave",
				nil,
			)
		case err != nil:
			return nil, internalAPIError(err)
		}
		// Zero role means there was no binding: this is the idempotent resume
		// (only the credential delete below may still have work to do), so the
		// response must not claim a detach happened.
		body.Detached = res.Role == db.FederationRoleSpoke
		if !body.Archived {
			project, err := cfg.DB.ProjectByID(ctx, in.ProjectID)
			if err != nil {
				return nil, internalAPIError(err)
			}
			body.Project = dbProjectToOut(project)
		}
		return &api.LeaveFederationReplicaResponse{Body: body}, nil
	})

	registerFederationWatch(humaAPI, cfg)

	huma.Register(humaAPI, huma.Operation{
		OperationID: "pollFederationProjectEvents",
		Method:      "GET",
		Path:        "/api/v1/projects/{project_id}/federation/events",
	}, func(ctx context.Context, in *api.FederationPollEventsRequest) (*api.FederationPollEventsResponse, error) {
		requestCtx := ctx
		operation := federationTransportOperation("pollFederationProjectEvents")
		var err error
		var principal federationPrincipal
		ctx, principal, err = authorizeFederationRequest(ctx, cfg, in.Authorization, in.ProjectID, "pull", operation)
		if err != nil {
			return nil, err
		}
		if err := rejectRelayCredentialOnLegacyEvents(principal); err != nil {
			return nil, err
		}
		if in.ProjectID <= 0 {
			return nil, api.NewError(http.StatusBadRequest, "validation", "project_id must be a positive integer", "", nil)
		}
		project, err := activeProjectByID(ctx, cfg.DB, in.ProjectID)
		if err != nil {
			return nil, err
		}
		ctx = db.WithFederationEventStream(ctx)
		if in.AfterID < 0 {
			return nil, api.NewError(400, "validation", "after_id must be non-negative", "", nil)
		}
		limit, err := resolveLimit(in.Limit)
		if err != nil {
			return nil, err
		}
		wait, err := federationPollWait(requestCtx, in.Wait)
		if err != nil {
			return nil, err
		}
		receiptOptIn := in.ReceiptEpoch.IsSet || in.ReceiptAfter.IsSet || in.ReceiptKeyID != ""
		if receiptOptIn {
			if !in.ReceiptEpoch.IsSet || !in.ReceiptAfter.IsSet {
				return nil, api.NewError(http.StatusBadRequest, "validation", "receipt_epoch and receipt_after must be provided together", "start direct receipt negotiation at receipt_epoch=1 and receipt_after=0", nil)
			}
			if in.ReceiptEpoch.Value <= 0 || in.ReceiptAfter.Value < 0 {
				return nil, api.NewError(http.StatusBadRequest, "validation", "receipt_epoch must be positive and receipt_after must be non-negative", "start direct receipt negotiation at receipt_epoch=1 and receipt_after=0", nil)
			}
			if in.IssueUID != "" || wait > 0 {
				return nil, api.NewError(http.StatusBadRequest, "validation", "direct receipts require an ordinary non-waiting project poll", "omit issue_uid and wait while negotiating direct receipts", nil)
			}
			if in.ReceiptKeyID != "" && len(in.ReceiptKeyID) != 64 {
				return nil, api.NewError(http.StatusBadRequest, "validation", "receipt_key_id must be a 64-character key ID", "use the key_id returned by direct_receipts", nil)
			}
		}
		holdUntil := time.Now().Add(wait)
		read := func(readCtx context.Context) (db.FederationReadResult, error) {
			params := db.FederationReadParams{ProjectID: in.ProjectID, Features: in.EventFeatures, AfterID: in.AfterID, IssueUID: in.IssueUID, Limit: limit}
			if receiptOptIn {
				params.ReceiptOptIn = true
				params.ReceiptEpoch = int64(in.ReceiptEpoch.Value)
				params.ReceiptAfter = int64(in.ReceiptAfter.Value)
				params.ReceiptKeyID = in.ReceiptKeyID
				if cfg.RootSigning != nil {
					params.ReceiptAuthorityUID = cfg.RootSigning.Signer().AuthorityUID
				}
			}
			result, err := cfg.DB.ReadFederation(readCtx, params)
			if err != nil {
				return result, federationFeatureError(err)
			}
			return result, nil
		}
		var waiter *federationPollWaiter
		if wait > 0 && in.IssueUID == "" && heldFederationPollAllowed(requestCtx) {
			var admitted bool
			if waiter, admitted = cfg.federationPollWaits.admit(cfg.Broadcaster, principal.EnrollmentID, project); admitted {
				defer waiter.release()
			}
		}
		reauthorize := func() (context.Context, error) {
			readCtx, _, err := reauthorizeFederationPoll(requestCtx, cfg, in.Authorization, in.ProjectID, operation)
			return readCtx, err
		}
		result, err := read(ctx)
		if err != nil {
			return nil, err
		}
		timedOut := false
		if waiter != nil {
			result, timedOut, err = holdFederationPoll(requestCtx, waiter, holdUntil, result, reauthorize, read)
			if err != nil {
				return nil, err
			}
		}
		if timedOut {
			releaseProjectAccess(requestCtx)
		} else {
			if _, err := reauthorize(); err != nil {
				return nil, err
			}
		}
		return &api.FederationPollEventsResponse{
			EventFeatures: db.SupportedEventFeatures, RequiredEventFeatures: result.RequiredFeatures,
			PollWaitMax: int(federationPollWaitMax / time.Second), WatchMax: federationWatchAdvertised(cfg),
			Body: api.PollEventsBody{Events: toEnvelopes(result.Events), NextAfterID: result.NextAfterID, ResetRequired: result.ResetAfterID > 0, ResetAfterID: result.ResetAfterID, DirectReceipts: result.DirectReceipts},
		}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID:  "ingestFederationProjectEvents",
		Method:       "POST",
		Path:         "/api/v1/projects/{project_id}/federation/events:ingest",
		MaxBodyBytes: 64 << 20,
	}, func(ctx context.Context, in *api.FederationIngestEventsRequest) (*api.FederationIngestEventsResponse, error) {
		ctx, principal, err := authorizeFederationRequest(ctx, cfg, in.Authorization, in.ProjectID, "push",
			federationTransportOperation("ingestFederationProjectEvents"))
		if err != nil {
			return nil, err
		}
		if err := rejectRelayCredentialOnLegacyEvents(principal); err != nil {
			return nil, err
		}
		if in.ProjectID <= 0 {
			return nil, api.NewError(http.StatusBadRequest, "validation", "project_id must be a positive integer", "", nil)
		}
		if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		for _, event := range in.Body.Events {
			required, err := db.PayloadRequiredFeatures(event.Type, string(event.Payload))
			if err != nil {
				return nil, federationIngestError(fmt.Errorf("%w: %w", db.ErrFederationIngestValidation, err))
			}
			if err := db.RequireEventFeatures(in.EventFeatures, required); err != nil {
				return nil, federationFeatureError(err)
			}
		}
		if err := validateFederationIngestSchemaVersion(in.Body.SchemaVersion); err != nil {
			return nil, err
		}
		if err := validateFederationAdoptionBaseline(in.Body.AdoptionBaseline, in.Body.AdoptionBaselineEndEventID); err != nil {
			return nil, err
		}
		moveSources, hasReference, err := authenticateFederationMoveSources(ctx, cfg, principal, in.Body.MoveSourceTokens)
		if err != nil {
			return nil, err
		}
		params := db.FederationIngestParams{
			MoveSourceEnrollmentIDs: moveSources,
			AuthorizeMove: func(ctx context.Context, transaction db.Transaction, sourceGrant db.FederationEnrollment, source db.Project) error {
				return authorizeFederationMoveSource(ctx, cfg, transaction, sourceGrant, source)
			},
			EventFeatures:                    in.EventFeatures,
			ProjectID:                        in.ProjectID,
			FederationEnrollmentID:           principal.EnrollmentID,
			SpokeInstanceUID:                 principal.SpokeInstanceUID,
			BoundActor:                       principal.Actor,
			AllowSnapshotAuthorPreservation:  principal.AllowAdoptionBaseline,
			AllowPartialNotEnrolled:          in.PartialNotEnrolled,
			AdoptionBaseline:                 in.Body.AdoptionBaseline,
			AdoptionBaselineEndSourceEventID: in.Body.AdoptionBaselineEndEventID,
			Events:                           federationIngestEventsToDB(in.Body.Events),
		}
		if cfg.RootSigning != nil {
			signer := cfg.RootSigning.Signer()
			params.DirectSigner = &signer
		}
		if hasReference {
			params.AuthorizeReference = func(ctx context.Context, tx db.Transaction, grant db.FederationEnrollment, project db.Project) error {
				return authorizeFederationReference(ctx, cfg, principal, tx, grant, project)
			}
		}
		result, err := cfg.DB.IngestFederationEvents(ctx, params)
		if err != nil {
			return nil, federationIngestError(err)
		}
		for _, reset := range result.Resets {
			cfg.Publish().Reset(reset.ProjectID, reset.EventID)
		}
		if err := federationFailpoint("after_federation_ingest_commit_before_broadcast"); err != nil {
			return nil, api.NewError(http.StatusInternalServerError, "federation_failpoint", err.Error(), "", nil)
		}
		cfg.Publish().EventsByProject(result.Events)
		var refusedEvents []api.FederationIngestRefusedEvent
		if len(result.RefusedEvents) > 0 {
			refusedEvents = make([]api.FederationIngestRefusedEvent, 0, len(result.RefusedEvents))
			for _, refused := range result.RefusedEvents {
				refusedEvents = append(refusedEvents, api.FederationIngestRefusedEvent{
					EventID:  refused.SourceEventID,
					EventUID: refused.EventUID,
					Code:     refused.Code,
					IssueUID: refused.IssueUID,
					Message:  refused.Message,
				})
			}
		}
		return &api.FederationIngestEventsResponse{EventFeatures: db.SupportedEventFeatures, RequiredEventFeatures: result.RequiredEventFeatures, Body: api.FederationIngestEventsBody{
			Accepted:            result.Accepted,
			Duplicates:          result.Duplicates,
			PushCursorEventID:   result.PushCursorEventID,
			SupersededEventUIDs: result.SupersededEventUIDs,
			RefusedEvents:       refusedEvents,
		}}, nil
	})
}

func validateFederationIngestSchemaVersion(schemaVersion int) error {
	current := db.CurrentSchemaVersion()
	if schemaVersion <= 0 {
		return api.NewError(http.StatusBadRequest, "invalid_federation_schema",
			"federation ingest schema_version is required", "", nil)
	}
	if schemaVersion > current {
		return api.NewError(http.StatusBadRequest, "unsupported_federation_schema",
			fmt.Sprintf("federation ingest schema_version %d is newer than hub schema_version %d", schemaVersion, current), "", nil)
	}
	return nil
}

func validateFederationAdoptionBaseline(adoptionBaseline string, endEventID int64) error {
	switch adoptionBaseline {
	case "":
		if endEventID != 0 {
			return api.NewError(http.StatusBadRequest, "invalid_adoption_baseline",
				"federation ingest adoption_baseline_end_event_id requires adoption_baseline", "", nil)
		}
		return nil
	case api.FederationAdoptionBaselineOpen, api.FederationAdoptionBaselineComplete:
		if endEventID <= 0 {
			return api.NewError(http.StatusBadRequest, "invalid_adoption_baseline",
				"federation ingest adoption_baseline_end_event_id must be positive", "", nil)
		}
		return nil
	default:
		return api.NewError(http.StatusBadRequest, "invalid_adoption_baseline",
			fmt.Sprintf("federation ingest adoption_baseline %q is invalid", adoptionBaseline), "", nil)
	}
}

func federationIngestEventsToDB(events []api.FederationIngestEventEnvelope) []db.FederationIngestEvent {
	out := make([]db.FederationIngestEvent, 0, len(events))
	for _, ev := range events {
		out = append(out, db.FederationIngestEvent{
			SourceEventID: ev.EventID,
			Event: db.RemoteEvent{
				EventUID:          ev.EventUID,
				OriginInstanceUID: ev.OriginInstanceUID,
				ProjectUID:        ev.ProjectUID,
				ProjectName:       ev.ProjectName,
				IssueUID:          ev.IssueUID,
				RelatedIssueUID:   ev.RelatedIssueUID,
				Type:              ev.Type,
				Actor:             ev.Actor,
				HLCPhysicalMS:     ev.HLCPhysicalMS,
				HLCCounter:        ev.HLCCounter,
				ContentHash:       ev.ContentHash,
				Payload:           ev.Payload,
				CreatedAt:         ev.CreatedAt,
			},
		})
	}
	return out
}

func federationIngestError(err error) error {
	var keyErr *db.RootSigningKeyError
	if errors.Is(err, db.ErrCronPermissionDenied) {
		return cronPermissionAPIError(err, http.StatusBadRequest)
	}
	if errors.Is(err, db.ErrUnsupportedEventFeatures) {
		return federationFeatureError(err)
	}
	switch {
	case errors.Is(err, db.ErrTransactionFinalizationFailed):
		return internalAPIError(err)
	case errors.As(err, new(*db.FederationProjectNotEnrolledError)):
		// Stays 403 so a spoke still pulls after the rejected push and learns
		// where the issue went.
		return api.NewError(http.StatusForbidden, db.FederationProjectNotEnrolledCode, err.Error(),
			"ask the hub operator which project holds this issue, join it from this spoke with push access and the same actor, then sync again", nil)
	case errors.Is(err, db.ErrFederationMoveSourceUnauthorized):
		return federationCredentialDenied()
	case errors.Is(err, ErrHostAccessDenied):
		return federationCredentialDenied()
	case errors.Is(err, ErrHostFederationAdmissionLimited):
		return api.NewError(http.StatusTooManyRequests, "admission_limited", "federation request admission is full", "", nil)
	case errors.Is(err, errHostFederationAccessUnavailable):
		return api.NewError(http.StatusServiceUnavailable, "access_unavailable", "federation transaction access decision unavailable", "", nil)
	case errors.Is(err, db.ErrRemoteEventConflict):
		return api.NewError(http.StatusConflict, "remote_event_conflict", err.Error(), "", nil)
	case errors.Is(err, db.ErrRemoteEventHashMismatch), errors.Is(err, db.ErrFederationIngestValidation):
		return api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
	case errors.As(err, &keyErr):
		return api.NewError(http.StatusServiceUnavailable, "root_signing_key_unavailable", err.Error(),
			"restore federation-root.key from backup and restart the daemon, or run kata federation root-key repin --project "+keyErr.Project, nil)
	case errors.Is(err, db.ErrNotFound):
		return api.NewError(http.StatusNotFound, "federation_not_found", err.Error(), "", nil)
	default:
		return internalAPIError(err)
	}
}

// federationRelayLeaveAPIError names the command that resolves a relay leave
// the ordinary route cannot finish: a relay keeps deliveries its hub never
// acknowledged, and only the local-only bridge disconnect may discard them.
func federationRelayLeaveAPIError(ctx context.Context, store db.Storage, binding db.FederationBinding, err error) error {
	if binding.RelayConfig == nil || (!errors.Is(err, db.ErrFederationResetBlockedByPendingPush) && !errors.Is(err, db.ErrFederationResetBlockedByDownstream)) {
		return federationReplicaAPIError(err)
	}
	project, lookupErr := store.ProjectByID(ctx, binding.ProjectID)
	if lookupErr != nil {
		return federationReplicaAPIError(err)
	}
	hint := fmt.Sprintf("let the bridge sync its retained deliveries, or detach a bridge whose hub is gone with `kata federation bridge disconnect --project %s --local-only`", shellquote.Quote(project.Name))
	if errors.Is(err, db.ErrFederationResetBlockedByDownstream) {
		hint = "revoke or detach the downstream relay enrollments with `kata federation revoke <id>`, then retry"
	}
	return api.NewError(http.StatusConflict, "federation_lifecycle_blocked", "this relay bridge holds deliveries or downstream enrollments that an ordinary leave cannot resolve", hint, nil)
}

// requireFederatedProjectForArchiveLeave lets project access holders archive
// through leave only when the project is actually federated, or when it is
// already archived so a leave whose cleanup failed after the detach can
// finish; an active standalone project is archived through its own route,
// which carries the same fence.
func requireFederatedProjectForArchiveLeave(ctx context.Context, store db.Storage, projectID int64) error {
	_, err := store.FederationBindingByProject(ctx, projectID)
	if err == nil {
		return nil
	}
	if !errors.Is(err, db.ErrNotFound) {
		return internalAPIError(err)
	}
	project, err := store.ProjectByID(ctx, projectID)
	if errors.Is(err, db.ErrNotFound) || (err == nil && project.DeletedAt == nil) {
		return projectAccessDenied()
	}
	if err != nil {
		return internalAPIError(err)
	}
	return nil
}

// abortFederationReplicaLeave serves the leave route's abort phase: a client
// whose hub revoke failed releases the leave it prepared.
func abortFederationReplicaLeave(
	ctx context.Context, cfg ServerConfig, projectID int64, disposition, preparationID string,
) (*api.LeaveFederationReplicaResponse, error) {
	if err := AbortFederationReplicaLeave(ctx, cfg.DB, cfg.federationCredentialStore(), projectID, preparationID); err != nil {
		switch {
		case errors.Is(err, db.ErrNotFound):
			return nil, api.NewError(http.StatusNotFound, "project_not_found", "project not found", "", nil)
		case errors.Is(err, ErrFederationReplicaLeaveStarted):
			return nil, api.NewError(http.StatusConflict, "federation_leave_started", err.Error(),
				"finish the leave with kata federation leave, or kata federation leave --local-only", nil)
		case errors.Is(err, config.ErrFederationCredentialConflict):
			return nil, api.NewError(http.StatusConflict, "federation_credential_conflict",
				"managed federation credential reservations conflict",
				"resolve the conflicting credentials, then retry leave", nil)
		default:
			return nil, federationReplicaAPIError(err)
		}
	}
	project, err := cfg.DB.ProjectByID(ctx, projectID)
	if err != nil {
		return nil, internalAPIError(err)
	}
	return &api.LeaveFederationReplicaResponse{Body: api.LeaveFederationReplicaResultBody{
		Disposition: disposition,
		Project:     dbProjectToOut(project),
	}}, nil
}

// federationLifecycleBlockedAPIError checks unconfirmed provider access first
// because that refusal also carries the pending-push error that prompted it.
func federationLifecycleBlockedAPIError(err error) *api.APIError {
	if errors.Is(err, errFederationProviderAccessUnconfirmed) {
		return api.NewError(http.StatusConflict, "federation_provider_access_unconfirmed", errFederationProviderAccessUnconfirmed.Error(), "retry leave once the credential provider confirms access ended", nil)
	}
	if errors.Is(err, db.ErrFederationResetBlockedByPendingPush) || errors.Is(err, db.ErrFederationResetBlockedByDownstream) {
		return api.NewError(http.StatusConflict, "federation_lifecycle_blocked", "federation change requires resolved deliveries and detached downstream enrollments", "sync retained work through root acceptance and explicitly revoke or detach descendants, then retry", nil)
	}
	return nil
}

func federationReplicaAPIError(err error) error {
	if busy := forwardedHubBusy(err); busy != nil {
		return busy
	}
	if apiErr := relayCrossProjectLinksAPIError(err); apiErr != nil {
		return apiErr
	}
	if errors.Is(err, db.ErrFederationProjectIdentityRequired) {
		return api.NewError(http.StatusConflict, "federation_project_identity_required", db.ErrFederationProjectIdentityRequired.Error(),
			"leave the joined projects still replaying this history before adopting this former project under a different UID", nil)
	}
	if apiErr := federationLifecycleBlockedAPIError(err); apiErr != nil {
		return apiErr
	}
	if errors.Is(err, db.ErrFederationNotSpoke) {
		return api.NewError(
			http.StatusConflict, "not_a_spoke",
			"federation binding is not a spoke", "", nil,
		)
	}
	if errors.Is(err, db.ErrUnsupportedEventFeatures) {
		return federationFeatureError(err)
	}
	var serviceErr *FederationReplicaError
	if !errors.As(err, &serviceErr) {
		return internalAPIError(err)
	}
	switch {
	case errors.Is(err, errFederationReplicaCapabilityMismatch):
		return api.NewError(
			http.StatusBadRequest, "federation_capability_mismatch",
			serviceErr.message, serviceErr.hint, nil,
		)
	case errors.Is(err, ErrFederationReplicaInvalidInput):
		return api.NewError(
			http.StatusBadRequest, "validation",
			serviceErr.message, serviceErr.hint, nil,
		)
	case errors.Is(err, ErrFederationReplicaBindingConflict):
		return api.NewError(
			http.StatusConflict, "federation_binding_conflict",
			serviceErr.message, serviceErr.hint, nil,
		)
	case errors.Is(err, errFederationReplicaSigningRequired):
		return api.NewError(
			http.StatusPreconditionRequired, "hub_signing_required",
			serviceErr.message, serviceErr.hint, nil,
		)
	case errors.Is(err, ErrFederationReplicaCredentialConflict):
		return api.NewError(
			http.StatusConflict, "federation_credential_conflict",
			serviceErr.message, serviceErr.hint, nil,
		)
	case errors.Is(err, ErrFederationReplicaHubUnavailable):
		return api.NewError(
			http.StatusBadGateway, "federation_hub_unavailable",
			serviceErr.message, serviceErr.hint, nil,
		)
	case errors.Is(err, errFederationReplicaProjectCollision):
		return api.NewError(
			http.StatusConflict, "federation_project_collision",
			serviceErr.message, serviceErr.hint, nil,
		)
	case errors.Is(err, errFederationReplicaProjectNotFound):
		return api.NewError(
			http.StatusNotFound, "federation_project_not_found",
			serviceErr.message, serviceErr.hint, nil,
		)
	case errors.Is(err, errFederationReplicaRejoinNameMismatch):
		return api.NewError(
			http.StatusConflict, "federation_rejoin_name_mismatch",
			serviceErr.message, serviceErr.hint, nil,
		)
	case errors.Is(err, errFederationReplicaIssueSyncConflict):
		return api.NewError(
			http.StatusConflict, "issue_sync_federation_conflict",
			serviceErr.message, serviceErr.hint, nil,
		)
	case errors.Is(err, errFederationReplicaExternalRootConflict):
		return api.NewError(
			http.StatusConflict, "external_root_federation_conflict",
			serviceErr.message, serviceErr.hint, nil,
		)
	default:
		return internalAPIError(err)
	}
}

func federationRebindCatalogByName(
	catalog []config.CatalogDaemonConfig,
	requested string,
) (config.CatalogDaemonConfig, error) {
	name := strings.TrimSpace(requested)
	if name == "" {
		return config.CatalogDaemonConfig{}, api.NewError(
			http.StatusBadRequest, "validation", "hub_catalog is required", "", nil,
		)
	}
	var match config.CatalogDaemonConfig
	matches := 0
	for _, entry := range catalog {
		if entry.Name == name {
			match = entry
			matches++
		}
	}
	if matches != 1 {
		return config.CatalogDaemonConfig{}, api.NewError(
			http.StatusBadRequest, "validation",
			"hub_catalog must name exactly one configured daemon", "", nil,
		)
	}
	return match, nil
}

func federationBindingToOut(binding db.FederationBinding) api.FederationBindingOut {
	return api.FederationBindingOut{
		ProjectID:            binding.ProjectID,
		Role:                 string(binding.Role),
		HubURL:               binding.HubURL,
		HubProjectID:         binding.HubProjectID,
		HubProjectUID:        binding.HubProjectUID,
		ReplayHorizonEventID: binding.ReplayHorizonEventID,
		PullCursorEventID:    binding.PullCursorEventID,
		PushEnabled:          binding.PushEnabled,
		PushCursorEventID:    binding.PushCursorEventID,
		Actor:                binding.Actor,
		Enabled:              binding.Enabled,
		CreatedAt:            binding.CreatedAt,
		UpdatedAt:            binding.UpdatedAt,
		LastSyncAt:           binding.LastSyncAt,
	}
}

// setFederationSpokeName sets a label, or clears it when name is empty.
func setFederationSpokeName(ctx context.Context, store db.Storage, uid, name string) error {
	err := store.SetFederationSpokeName(ctx, uid, name)
	if apiErr := federationSpokeNameAPIError(err); apiErr != nil {
		return apiErr
	}
	if errors.Is(err, db.ErrNotFound) {
		return api.NewError(http.StatusNotFound, "federation_enrollment_not_found", "spoke has no enrollment", "", nil)
	}
	if err != nil {
		return internalAPIError(err)
	}
	return nil
}

// federationSpokeNameAPIError maps label failures; nil means err is not one.
func federationSpokeNameAPIError(err error) error {
	if errors.Is(err, db.ErrFederationSpokeNameConflict) {
		return api.NewError(http.StatusConflict, "federation_spoke_name_conflict", err.Error(), "", nil)
	}
	if errors.Is(err, db.ErrFederationSpokeNameValidation) {
		return api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
	}
	return nil
}

// federationSpokeName reads one instance's current label for a response.
func federationSpokeName(ctx context.Context, store db.Storage, uid string) (string, error) {
	names, err := store.ListFederationSpokeNames(ctx)
	if err != nil {
		return "", internalAPIError(err)
	}
	return names[uid], nil
}

// federationSpokeNameForCredentialResponse keeps optional metadata lookup
// failures from hiding a token after the enrollment or rotation has committed.
func federationSpokeNameForCredentialResponse(ctx context.Context, store db.Storage, uid string) string {
	name, err := federationSpokeName(ctx, store, uid)
	if err != nil {
		return ""
	}
	return name
}

func federationEnrollmentToOut(enrollment db.FederationEnrollment, token string) api.FederationEnrollmentOut {
	return api.FederationEnrollmentOut{
		ID:               enrollment.ID,
		SpokeInstanceUID: enrollment.SpokeInstanceUID,
		ProjectID:        enrollment.ProjectID,
		Capabilities:     enrollment.Capabilities,
		Actor:            enrollment.Actor,
		CreatedAt:        enrollment.CreatedAt,
		UpdatedAt:        enrollment.UpdatedAt,
		RevokedAt:        enrollment.RevokedAt,
		Token:            token,
	}
}

func federationStatusBody(
	ctx context.Context,
	store db.Storage,
	credentialStore config.FederationCredentialStore,
	projectReconciler func(string) (api.FederationConfigReconciliationStatus, bool),
	projectID *int64,
	includeArchived bool,
) (api.FederationStatusBody, error) {
	bindings, err := federationStatusBindings(ctx, store, projectID)
	if err != nil {
		return api.FederationStatusBody{}, err
	}
	var byUID, byLocalUID map[string]config.FederationCredential
	if managed, ok := credentialStore.(config.FederationManagedCredentialStore); ok {
		savedCredentials, err := managed.ListManagedFederationCredentials(ctx)
		if err != nil && len(bindings) == 0 {
			return api.FederationStatusBody{}, internalAPIError(err)
		}
		// A failed snapshot must not hide existing bindings. Their ordinary
		// credential lookup below reports "unreadable" without default values.
		byUID = make(map[string]config.FederationCredential, len(savedCredentials))
		byLocalUID = make(map[string]config.FederationCredential, len(savedCredentials))
		for _, saved := range savedCredentials {
			if saved.Credential.Provider != nil {
				byUID[saved.ProjectUID] = saved.Credential
				byLocalUID[saved.Credential.Provider.LocalProjectUID] = saved.Credential
			}
		}
	}
	out := api.FederationStatusBody{Statuses: make([]api.FederationProjectStatus, 0, len(bindings))}
	for _, binding := range bindings {
		status, err := federationProjectStatus(ctx, store, credentialStore, byUID, binding, includeArchived)
		if err != nil {
			if projectID == nil && isProjectNotFound(err) {
				continue
			}
			return api.FederationStatusBody{}, err
		}
		out.Statuses = append(out.Statuses, status)
	}
	// A provider request can be waiting for approval before a binding exists,
	// or retained after leave. A configured mapping may also still be pending
	// before its first credential reservation is written. Both must remain
	// visible in ordinary status.
	if byUID != nil || projectReconciler != nil {
		projects, err := store.ListProjectsIncludingArchived(ctx)
		if err != nil {
			return api.FederationStatusBody{}, internalAPIError(err)
		}
		for _, project := range projects {
			if (projectID != nil && project.ID != *projectID) || (!includeArchived && project.DeletedAt != nil) ||
				slices.ContainsFunc(bindings, func(b db.FederationBinding) bool { return b.ProjectID == project.ID }) {
				continue
			}
			saved, found := byUID[project.UID]
			if !found {
				saved, found = byLocalUID[project.UID]
			}
			if found {
				metadata := saved.Metadata()
				out.Statuses = append(out.Statuses, api.FederationProjectStatus{
					ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Role: "standalone",
					HubURL: metadata.HubURL, HubProjectID: metadata.HubProjectID,
					CredentialStatus: metadata.Status, ProviderStatus: metadata.ProviderStatus, CredentialExpiresAt: metadata.ExpiresAt,
				})
				continue
			}
			if projectReconciler != nil {
				if _, ok := projectReconciler(project.Name); ok {
					out.Statuses = append(out.Statuses, api.FederationProjectStatus{
						ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Role: "standalone",
					})
				}
			}
		}
	}
	if projectReconciler != nil {
		for i := range out.Statuses {
			if rec, ok := projectReconciler(out.Statuses[i].ProjectName); ok {
				out.Statuses[i].Reconciliation = &rec
			}
		}
	}
	return out, nil
}

func isProjectNotFound(err error) bool {
	var apiErr *api.APIError
	return errors.As(err, &apiErr) &&
		apiErr != nil &&
		apiErr.Status == http.StatusNotFound &&
		apiErr.Code == "project_not_found"
}

func federationStatusBindings(ctx context.Context, store db.Storage, projectID *int64) ([]db.FederationBinding, error) {
	if projectID == nil {
		bindings, err := store.ListFederationBindings(ctx)
		if err != nil {
			return nil, internalAPIError(err)
		}
		return bindings, nil
	}
	if _, err := activeProjectByID(ctx, store, *projectID); err != nil {
		return nil, err
	}
	binding, err := store.FederationBindingByProject(ctx, *projectID)
	if errors.Is(err, db.ErrNotFound) {
		return []db.FederationBinding{}, nil
	}
	if err != nil {
		return nil, internalAPIError(err)
	}
	return []db.FederationBinding{binding}, nil
}

// finishFederationProjectStatus completes a project status. Compact reads skip
// relay checkpoint measurement; omitErrors then removes error text, which the
// browser must not receive.
func finishFederationProjectStatus(ctx context.Context, cfg ServerConfig, body *api.FederationStatusBody, compact, omitErrors bool) error {
	addFederationSyncRetryStatus(ctx, cfg, body.Statuses)
	if !compact {
		if err := addFederationRelayCapacityStatus(ctx, cfg, body); err != nil {
			return err
		}
	}
	if omitErrors {
		omitFederationStatusErrors(body.Statuses)
	}
	return nil
}

// federationSyncRetryReader reads the holds the runner leader saved for the
// other daemons on a shared database.
type federationSyncRetryReader interface {
	FederationSyncRetries(ctx context.Context) (map[int64]api.FederationSyncRetry, error)
}

// addFederationSyncRetryStatus attaches the runner's retry schedule to each
// spoke binding it is holding back. This daemon's runner answers first;
// otherwise the leader's saved holds do, read only when a spoke is listed.
func addFederationSyncRetryStatus(ctx context.Context, cfg ServerConfig, statuses []api.FederationProjectStatus) {
	if !slices.ContainsFunc(statuses, func(s api.FederationProjectStatus) bool { return s.Role == string(db.FederationRoleSpoke) }) {
		return
	}
	var saved map[int64]api.FederationSyncRetry
	if reader, ok := cfg.DB.(federationSyncRetryReader); ok {
		if holds, err := reader.FederationSyncRetries(ctx); err == nil {
			saved = holds
		}
	}
	for i := range statuses {
		status := &statuses[i]
		if status.Role != string(db.FederationRoleSpoke) {
			continue
		}
		if cfg.FederationSyncRetry != nil {
			if retry, ok := cfg.FederationSyncRetry(status.ProjectID, federationPauseHubURL(ctx, cfg.DB, status.ProjectID)); ok {
				status.SyncRetry = &retry
				continue
			}
		}
		if hold, ok := saved[status.ProjectID]; ok {
			status.SyncRetry = &hold
		}
	}
}

// federationPauseHubURL returns the hub URL whose pause holds the project's
// downloads, or "" when the binding is missing or relays.
func federationPauseHubURL(ctx context.Context, store db.Storage, projectID int64) string {
	binding, err := store.FederationBindingByProject(ctx, projectID)
	if err != nil || binding.RelayConfig != nil {
		return ""
	}
	return binding.HubURL
}

// omitFederationStatusErrors clears every error text in statuses and flags a
// removed sync error so readers can still show that attention is needed.
func omitFederationStatusErrors(statuses []api.FederationProjectStatus) {
	for i := range statuses {
		s := &statuses[i]
		s.HasSyncError = s.LastError != nil && *s.LastError != ""
		s.LastError = nil
		s.LastHubErrors = nil
		s.RelayCheckpointError = ""
		if s.Embedding != nil {
			s.Embedding.LastError = ""
		}
		for j := range s.ActiveQuarantines {
			s.ActiveQuarantines[j].Error = ""
		}
	}
}

func federationProjectStatus(
	ctx context.Context,
	store db.Storage,
	credentialStore config.FederationCredentialStore,
	providers map[string]config.FederationCredential,
	binding db.FederationBinding,
	includeArchived bool,
) (api.FederationProjectStatus, error) {
	project, err := activeProjectByID(ctx, store, binding.ProjectID)
	if includeArchived && isProjectNotFound(err) {
		// include=archived: an archived project's binding is still real —
		// leave needs it to run the bound path (idempotent hub revoke +
		// teardown) instead of misclassifying the spoke as standalone.
		project, err = store.ProjectByID(ctx, binding.ProjectID)
		if errors.Is(err, db.ErrNotFound) {
			return api.FederationProjectStatus{}, api.NewError(http.StatusNotFound, "project_not_found", "project not found", "", nil)
		} else if err != nil {
			return api.FederationProjectStatus{}, internalAPIError(err)
		}
	} else if err != nil {
		return api.FederationProjectStatus{}, err
	}
	syncStatus, err := store.FederationSyncStatusByProject(ctx, binding.ProjectID)
	if errors.Is(err, db.ErrNotFound) {
		syncStatus = db.FederationSyncStatus{}
	} else if err != nil {
		return api.FederationProjectStatus{}, internalAPIError(err)
	}
	pendingPush, pendingHighWater, err := federationPendingPushStats(ctx, store, binding)
	if err != nil {
		return api.FederationProjectStatus{}, internalAPIError(err)
	}
	enrollments, err := federationEnrollmentCount(ctx, store, binding)
	if err != nil {
		return api.FederationProjectStatus{}, internalAPIError(err)
	}
	liveClaims, err := federationLiveClaimCount(ctx, store, binding.ProjectID)
	if err != nil {
		return api.FederationProjectStatus{}, internalAPIError(err)
	}
	pendingClaims, err := federationPendingClaimCount(ctx, store, binding.ProjectID)
	if err != nil {
		return api.FederationProjectStatus{}, internalAPIError(err)
	}
	activeQuarantines, err := store.ActiveFederationQuarantinesByProject(ctx, binding.ProjectID)
	if err != nil {
		return api.FederationProjectStatus{}, internalAPIError(err)
	}
	recentViolations, unresolvedViolationCount, err := store.UnresolvedClaimViolationsForProject(ctx, binding.ProjectID, 5)
	if err != nil {
		return api.FederationProjectStatus{}, internalAPIError(err)
	}
	var credentialMetadata config.FederationCredentialMetadata
	if binding.Role == db.FederationRoleSpoke {
		if saved, found := providers[project.UID]; found {
			credentialMetadata = saved.Metadata()
		} else {
			credentialMetadata = config.FederationCredentialMetadataFromStore(ctx, credentialStore, project.UID)
		}
	}
	// The credential's allow_insecure is only meaningful for the hub it was
	// recorded for: a stale credential from an older enrollment (e.g. a
	// tokenless rejoin that skipped the credential rewrite) must not authorize
	// plaintext bearer transport to the binding's CURRENT hub. Same URL
	// normalization as the leave client's catalog matching.
	credentialAllowInsecure := credentialMetadata.AllowInsecure &&
		credentialMetadata.HubProjectID == binding.HubProjectID &&
		strings.TrimRight(credentialMetadata.HubURL, "/") == strings.TrimRight(binding.HubURL, "/")
	var lastError *string
	var lastHubErrors []api.ErrorBody
	if syncStatus.LastError != nil {
		formatted := readableFederationStatusErrors(*syncStatus.LastError)
		lastError = &formatted
		lastHubErrors = federationStatusHubErrors(*syncStatus.LastError)
	}
	return api.FederationProjectStatus{
		ProjectID:     project.ID,
		ProjectUID:    project.UID,
		ProjectName:   project.Name,
		Role:          string(binding.Role),
		Enabled:       binding.Enabled,
		PushEnabled:   binding.PushEnabled,
		BoundActor:    binding.Actor,
		HubURL:        binding.HubURL,
		HubProjectID:  binding.HubProjectID,
		HubProjectUID: binding.HubProjectUID,
		Capabilities:  credentialMetadata.Capabilities,
		// Opt-ins union: the binding is the durable record (it survives a
		// credential loss during leave recovery); the same-hub credential copy
		// keeps bindings recorded before allow_insecure was persisted working.
		AllowInsecure:               binding.AllowInsecure || credentialAllowInsecure,
		CredentialStatus:            credentialMetadata.Status,
		ProviderStatus:              credentialMetadata.ProviderStatus,
		CredentialExpiresAt:         credentialMetadata.ExpiresAt,
		PullCursorEventID:           binding.PullCursorEventID,
		PushCursorEventID:           binding.PushCursorEventID,
		PendingPushCount:            pendingPush,
		PendingPushHighWaterEventID: pendingHighWater,
		EnrollmentCount:             enrollments,
		LiveClaimCount:              liveClaims,
		PendingClaimCount:           pendingClaims,
		ActiveQuarantineCount:       int64(len(activeQuarantines)),
		ActiveQuarantines:           federationQuarantineSummaries(activeQuarantines),
		ResetBlocker:                federationResetBlocker(pendingPush, activeQuarantines),
		UnresolvedViolationCount:    unresolvedViolationCount,
		RecentViolationCount:        int64(len(recentViolations)),
		RecentViolations:            federationViolationSummaries(recentViolations),
		LastSyncAt:                  binding.LastSyncAt,
		LastSuccessfulSyncAt: latestTime(binding.LastSyncAt,
			syncStatus.LastPullSuccessAt, syncStatus.LastPushSuccessAt),
		LastPullStartedAt: syncStatus.LastPullStartedAt,
		LastPullSuccessAt: syncStatus.LastPullSuccessAt,
		LastPushStartedAt: syncStatus.LastPushStartedAt,
		LastPushSuccessAt: syncStatus.LastPushSuccessAt,
		LastErrorAt:       syncStatus.LastErrorAt,
		LastError:         lastError,
		LastHubErrors:     lastHubErrors,
		LastResetAt:       syncStatus.LastResetAt,
	}, nil
}

func readableFederationStatusErrors(stored string) string {
	lines := strings.Split(stored, "\n")
	for i, line := range lines {
		prefix, body, ok := api.ParsePrefixedErrorEnvelope(line)
		if !ok || body.Code == "" || body.Message == "" {
			continue
		}
		lines[i] = prefix + body.Code + ": " + body.Message
		if body.Hint != "" {
			lines[i] = strings.TrimSuffix(lines[i], ".") + ". " + body.Hint
		}
		// Keep the original envelope when it contains details the summary omits.
		raw := line[len(prefix):]
		if len(body.Data) > 0 {
			lines[i] += " " + raw
		}
	}
	return strings.Join(lines, "\n")
}

// federationStatusHubErrors lists the hub error responses in a stored sync
// error, one per line, so readers can act on codes instead of display text.
func federationStatusHubErrors(stored string) []api.ErrorBody {
	var out []api.ErrorBody
	for line := range strings.SplitSeq(stored, "\n") {
		if _, body, ok := api.ParsePrefixedErrorEnvelope(line); ok && body.Code != "" {
			out = append(out, body)
		}
	}
	return out
}

func federationQuarantineSummaries(quarantines []db.FederationQuarantine) []api.FederationQuarantineSummary {
	out := make([]api.FederationQuarantineSummary, 0, len(quarantines))
	for _, q := range quarantines {
		out = append(out, federationQuarantineSummary(q))
	}
	return out
}

func federationQuarantineSummary(q db.FederationQuarantine) api.FederationQuarantineSummary {
	return api.FederationQuarantineSummary{
		ID:           q.ID,
		Direction:    string(q.Direction),
		FirstEventID: q.FirstEventID,
		LastEventID:  q.LastEventID,
		EventUIDs:    q.EventUIDs,
		Error:        readableFederationStatusErrors(q.Error),
		CreatedAt:    q.CreatedAt,
	}
}

func federationResetBlocker(pendingPush int64, quarantines []db.FederationQuarantine) string {
	if len(quarantines) > 0 {
		return "quarantine"
	}
	if pendingPush > 0 {
		return "pending_push"
	}
	return ""
}

func federationViolationSummaries(violations []db.ClaimViolationSummary) []api.FederationViolationSummary {
	out := make([]api.FederationViolationSummary, 0, len(violations))
	for _, v := range violations {
		out = append(out, api.FederationViolationSummary{
			EventID:                    v.EventID,
			EventUID:                   v.EventUID,
			IssueUID:                   v.IssueUID,
			ShortID:                    v.IssueShortID,
			OffendingEventUID:          v.OffendingEventUID,
			OffendingEventType:         v.OffendingEventType,
			OffendingOriginInstanceUID: v.OffendingOriginInstanceUID,
			Reason:                     v.Reason,
			Actor:                      v.Actor,
			At:                         v.At,
		})
	}
	return out
}

func federationPendingPushStats(ctx context.Context, store db.Storage, binding db.FederationBinding) (int64, int64, error) {
	if binding.Role != db.FederationRoleSpoke || !binding.PushEnabled {
		return 0, 0, nil
	}
	return store.PendingFederationPushStats(ctx, binding.ProjectID, store.InstanceUID(), binding.PushCursorEventID)
}

func federationEnrollmentCount(ctx context.Context, store db.Storage, binding db.FederationBinding) (int64, error) {
	// Negotiated relay spokes can own active descendant grants too; those
	// grants block detach and reset just like enrollments on a hub.
	servesDescendants := binding.Role == db.FederationRoleSpoke &&
		binding.RelayConfig != nil && binding.RelayConfig.ServeDownstream
	if binding.Role != db.FederationRoleHub && !servesDescendants {
		return 0, nil
	}
	return store.CountActiveFederationEnrollments(ctx, binding.ProjectID)
}

func federationLiveClaimCount(ctx context.Context, store db.Storage, projectID int64) (int64, error) {
	return store.CountLiveClaims(ctx, projectID)
}

func federationPendingClaimCount(ctx context.Context, store db.Storage, projectID int64) (int64, error) {
	return store.CountPendingClaims(ctx, projectID)
}

func latestTime(times ...*time.Time) *time.Time {
	var latest *time.Time
	for _, candidate := range times {
		if candidate == nil {
			continue
		}
		if latest == nil || candidate.After(*latest) {
			latest = candidate
		}
	}
	return latest
}

func enabledHubFederationBody(ctx context.Context, store db.Storage, projectID int64) (api.ProjectFederationBody, error) {
	binding, err := store.FederationBindingByProject(ctx, projectID)
	if err != nil {
		return api.ProjectFederationBody{}, federationError(err)
	}
	if binding.Role != db.FederationRoleHub || !binding.Enabled {
		return api.ProjectFederationBody{}, api.NewError(http.StatusConflict, "federation_not_enabled", "project must be an enabled federation hub", "", nil)
	}
	return projectFederationBody(ctx, store, projectID)
}

func projectFederationBody(ctx context.Context, store db.Storage, projectID int64) (api.ProjectFederationBody, error) {
	return buildProjectFederationBody(ctx, store, projectID, true)
}

func buildProjectFederationBody(ctx context.Context, store db.Storage, projectID int64, refreshBaseline bool) (api.ProjectFederationBody, error) {
	project, err := activeProjectByID(ctx, store, projectID)
	if err != nil {
		return api.ProjectFederationBody{}, err
	}
	binding, err := store.FederationBindingByProject(ctx, projectID)
	if err != nil {
		return api.ProjectFederationBody{}, federationError(err)
	}
	if refreshBaseline && binding.Role == db.FederationRoleHub && binding.Enabled {
		resetTo, err := store.PurgeResetCheck(ctx, binding.ReplayHorizonEventID, projectID)
		if err != nil {
			return api.ProjectFederationBody{}, internalAPIError(err)
		}
		if resetTo > 0 {
			binding, _, err = store.RefreshProjectFederationBaseline(ctx, projectID, "federation")
			if err != nil {
				return api.ProjectFederationBody{}, internalAPIError(err)
			}
		}
	}
	through := binding.ReplayHorizonEventID
	maxSnapshot, err := store.MaxFederationBaselineEventID(ctx, projectID, binding.ReplayHorizonEventID)
	if err != nil {
		return api.ProjectFederationBody{}, internalAPIError(err)
	}
	if maxSnapshot > 0 {
		through = maxSnapshot
	}
	return api.ProjectFederationBody{
		NativeCronWrites:       binding.Role == db.FederationRoleHub && binding.Enabled,
		ProjectID:              project.ID,
		ProjectUID:             project.UID,
		ProjectName:            project.Name,
		ReplayHorizonEventID:   binding.ReplayHorizonEventID,
		BaselineThroughEventID: through,
	}, nil
}

func federationError(err error) error {
	if errors.Is(err, db.ErrNotFound) {
		return api.NewError(404, "federation_not_found", "federation metadata not found", "", nil)
	}
	if errors.Is(err, db.ErrIssueSyncFederationBinding) {
		return issueSyncFederationConflict()
	}
	if errors.Is(err, db.ErrFederationNotEnabled) {
		return api.NewError(http.StatusConflict, "federation_not_enabled", err.Error(), "", nil)
	}
	return internalAPIError(err)
}

// issueSyncFederationConflict reports a 409 for the lifecycle rule that an
// issue-synced project cannot become a federation spoke.
func issueSyncFederationConflict() error {
	return api.NewError(409, "issue_sync_federation_conflict",
		"project has issue sync enabled; run GitHub sync on the federation hub, or disable issue sync before joining this project as a spoke", "", nil)
}

func federationFeatureError(err error) error {
	if errors.Is(err, db.ErrFederationCursorAhead) {
		return api.NewError(http.StatusConflict, "federation_cursor_ahead", err.Error(), "If the administrator restored a backup, run `kata federation leave <project>` on this computer. Get a fresh `kata federation join` command from the hub administrator and run it without `--adopt-existing`. Changes the backup lost stay on this computer and aren't sent back. If the administrator is rebuilding the hub's local project copy, wait for its next successful sync, then retry. Ask the administrator which operation ran if you're unsure. Restore guide: https://katatracker.com/docs/operations/backup-restore/", nil)
	}
	if errors.Is(err, db.ErrUnsupportedEventFeatures) {
		return api.NewError(http.StatusConflict, "unsupported_event_features", err.Error(), "Upgrade the peer to support the required event features listed in this error", nil)
	}
	return federationError(err)
}

func validateFederationLeaveDisposition(ctx context.Context, lifecycle db.RelayLifecycleStore, projectID int64, detach bool) error {
	if detach {
		return lifecycle.ValidateFederationLeave(ctx, projectID)
	}
	return lifecycle.ValidateRelayLifecycle(ctx, projectID)
}
