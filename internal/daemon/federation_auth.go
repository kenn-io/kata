package daemon

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

type federationPrincipal struct {
	request                      HostFederationAccessRequest
	RelayBindingUID              string
	RelayProtocolVersion         int
	RelayServeDownstream         bool
	RelayResetEpoch              int64
	ScopedProjectID              int64
	EnrollmentID                 int64
	SpokeInstanceUID             string
	Capabilities                 string
	Actor                        string
	AllowAdoptionSnapshotAuthors bool
	AllowAdoptionBaseline        bool
}

type federationAuthorization struct {
	capability       string
	principal        federationPrincipal
	transactionFence db.TransactionFence
	projectUID       string
	peerCheck        db.ProjectAccessTransactionCheck
}

type federationAuthorizationContextKey struct{}

type cachedFederationAuthorization struct {
	authHeader    string
	projectID     int64
	capability    string
	operation     HostFederationOperation
	authorization federationAuthorization
}

func authorizeFederationRequest(
	ctx context.Context,
	cfg ServerConfig,
	authHeader string,
	projectID int64,
	capability string,
	operation HostFederationOperation,
) (context.Context, federationPrincipal, error) {
	return authorizeFederationRequestForCapabilities(ctx, cfg, authHeader, projectID, []string{capability}, operation)
}

// authorizeFederationRequestForCapabilities accepts one of the route's explicit
// federation directions. Metadata is shared by push and pull clients for wire
// feature negotiation; the successful direction still controls its transaction
// fence and host access decision.
func authorizeFederationRequestForCapabilities(
	ctx context.Context,
	cfg ServerConfig,
	authHeader string,
	projectID int64,
	capabilities []string,
	operation HostFederationOperation,
) (context.Context, federationPrincipal, error) {
	capabilityKey := strings.Join(capabilities, ",")
	authorization, ok := federationAuthorizationFromContext(
		ctx, authHeader, projectID, capabilityKey, operation,
	)
	if !ok {
		var err error
		authorization, err = evaluateFederationRequestForCapabilities(
			ctx, cfg, authHeader, projectID, capabilities, operation,
		)
		if err != nil {
			return ctx, federationPrincipal{}, err
		}
	}
	ctx = withFederationProjectAuthority(ctx, authorization)
	return db.WithAdditionalTransactionFence(ctx, authorization.transactionFence),
		authorization.principal, nil
}

func withFederationAuthorization(
	ctx context.Context,
	authHeader string,
	projectID int64,
	capability string,
	operation HostFederationOperation,
	authorization federationAuthorization,
) context.Context {
	ctx = withFederationProjectAuthority(ctx, authorization)
	return context.WithValue(ctx, federationAuthorizationContextKey{}, cachedFederationAuthorization{
		authHeader: authHeader, projectID: projectID, capability: capability,
		operation: operation, authorization: authorization,
	})
}

func withFederationProjectAuthority(ctx context.Context, authorization federationAuthorization) context.Context {
	projects := []string{authorization.projectUID}
	if decision, _ := ctx.Value(projectAccessContextKey{}).(*ProjectAccessDecision); decision != nil {
		projects = narrowProjectUIDs(projects, decision.fixedUIDs)
		decision.Actor = authorization.principal.Actor
		decision.ProjectUIDs = projects
		decision.targets = projects
	}
	original := ctx
	ctx = db.WithAuthorizedProjects(ctx, projects)
	if authorization.peerCheck != nil {
		ctx = db.WithProjectAccessTransactionCheck(ctx, func(checkCtx context.Context, tx db.Transaction, projectUID string) error {
			if projectUID == authorization.projectUID {
				return db.CheckProjectAccessTransaction(original, tx, projectUID)
			}
			return authorization.peerCheck(checkCtx, tx, projectUID)
		})
	}
	return ctx
}

func federationAuthorizationFromContext(
	ctx context.Context,
	authHeader string,
	projectID int64,
	capability string,
	operation HostFederationOperation,
) (federationAuthorization, bool) {
	cached, ok := ctx.Value(federationAuthorizationContextKey{}).(cachedFederationAuthorization)
	// The whole operation is compared, not just its ID: a cached authorization
	// for a non-mutating call carries no transaction fence, so it must never be
	// reused by a mutating call for the same route.
	if !ok || cached.authHeader != authHeader || cached.projectID != projectID ||
		cached.capability != capability || cached.operation != operation {
		return federationAuthorization{}, false
	}
	return cached.authorization, true
}

func evaluateFederationRequest(
	ctx context.Context,
	cfg ServerConfig,
	authHeader string,
	projectID int64,
	capability string,
	operation HostFederationOperation,
) (federationAuthorization, error) {
	return evaluateFederationRequestForCapabilities(ctx, cfg, authHeader, projectID, []string{capability}, operation)
}

func evaluateFederationRequestForCapabilities(
	ctx context.Context,
	cfg ServerConfig,
	authHeader string,
	projectID int64,
	capabilities []string,
	operation HostFederationOperation,
) (federationAuthorization, error) {
	if !strings.HasPrefix(authHeader, authBearerPrefix) {
		return federationAuthorization{}, api.NewError(http.StatusUnauthorized, "auth_required",
			"Authorization bearer required", "", nil)
	}
	token := strings.TrimPrefix(authHeader, authBearerPrefix)
	if token == "" {
		return federationAuthorization{}, api.NewError(http.StatusUnauthorized, "auth_required",
			"Authorization bearer required", "", nil)
	}

	var enrollment db.FederationEnrollment
	capability := ""
	for _, candidate := range capabilities {
		var err error
		enrollment, err = cfg.DB.AuthorizeFederationToken(ctx, token, projectID, candidate)
		if err == nil {
			capability = candidate
			break
		}
		if !errors.Is(err, db.ErrNotFound) {
			return federationAuthorization{}, internalAPIErrorForContext(ctx, err)
		}
	}
	if capability == "" {
		return federationAuthorization{}, api.NewError(http.StatusForbidden, "auth_invalid",
			"federation token is invalid for this project or capability", "", nil)
	}
	var (
		project db.Project
		err     error
	)
	if _, authenticated := PrincipalFromContext(ctx); authenticated {
		project, err = activeProjectByID(ctx, cfg.DB, projectID)
	} else {
		// A native enrollment is itself the authenticated transport principal.
		// The outer project middleware can only supply anonymous scope before
		// this token is validated, so resolve the target first and apply the
		// enrollment actor's project boundary below.
		project, err = cfg.DB.ProjectByID(ctx, projectID)
		if errors.Is(err, db.ErrNotFound) || (err == nil && project.DeletedAt != nil) {
			err = api.NewError(http.StatusNotFound, "project_not_found", "project not found", "", nil)
		} else if err != nil {
			err = internalAPIErrorForContext(ctx, err)
		}
	}
	if err != nil {
		return federationAuthorization{}, err
	}
	accessCtx := ctx
	if _, authenticated := PrincipalFromContext(ctx); !authenticated {
		// The outer HTTP scope for a native federation bearer is anonymous until
		// the enrollment has been validated. Recompute this one membership check
		// from the enrollment actor, then replace the request scope below with
		// that actor's single authorized project.
		accessCtx = db.WithAuthorizedProjects(ctx, nil)
	}
	allowed, err := cfg.DB.ProjectAccessibleToActor(accessCtx, enrollment.Actor, project.UID)
	if err != nil {
		return federationAuthorization{}, internalAPIErrorForContext(ctx, err)
	}
	if !allowed {
		return federationAuthorization{}, projectAccessDenied()
	}
	var transactionFence db.TransactionFence
	if operation.Mutation {
		transactionFence = sanitizeNativeFederationTransactionFence(
			cfg.DB.FederationEnrollmentTransactionFence(enrollment, projectID, capability),
		)
		transactionFence = composeFederationTransactionFences(transactionFence, sanitizeNativeFederationTransactionFence(cfg.DB.ProjectAccessTransactionFence(enrollment.Actor, []string{project.UID})))
	}
	request := HostFederationAccessRequest{Enrollment: enrollment, EnrollmentProjectUID: project.UID, Project: project, Capability: capability, Operation: operation}
	if cfg.HostFederationAccess != nil {
		decision, accessErr := cfg.HostFederationAccess.AuthorizeFederation(ctx, request)
		if errors.Is(accessErr, ErrHostAccessDenied) {
			return federationAuthorization{}, federationCredentialDenied()
		}
		if errors.Is(accessErr, ErrHostFederationAdmissionLimited) {
			return federationAuthorization{}, api.NewError(http.StatusTooManyRequests,
				"admission_limited", "federation request admission is full", "", nil)
		}
		if api.IsClientCanceled(ctx, accessErr) {
			return federationAuthorization{}, api.NewClientClosedError()
		}
		if accessErr != nil {
			return federationAuthorization{}, api.NewError(http.StatusServiceUnavailable,
				"access_unavailable", "federation credential authorization is unavailable", "", nil)
		}
		if operation.Mutation && decision.TransactionFence == nil {
			return federationAuthorization{}, api.NewError(http.StatusServiceUnavailable,
				"access_unavailable", "federation transaction access decision unavailable", "", nil)
		}
		transactionFence = composeFederationTransactionFences(
			transactionFence,
			sanitizeFederationTransactionFence(decision.TransactionFence),
		)
	}
	var peerCheck db.ProjectAccessTransactionCheck
	if operation.ID == "offerRelayDeliveries" || operation.ID == "getRelayReset" {
		peerCheck = func(checkCtx context.Context, tx db.Transaction, peerUID string) error {
			if decision, _ := checkCtx.Value(projectAccessContextKey{}).(*ProjectAccessDecision); decision != nil && decision.fixedUIDs != nil && !slices.Contains(decision.fixedUIDs, peerUID) {
				return projectAccessDenied()
			}
			if err := cfg.DB.ProjectAccessTransactionFence(enrollment.Actor, []string{peerUID})(checkCtx, tx); err != nil {
				if errors.Is(err, db.ErrNotFound) {
					return projectAccessDenied()
				}
				if api.IsClientCanceled(checkCtx, err) {
					return err
				}
				return errors.Join(errHostFederationAccessUnavailable, err)
			}
			peer, err := cfg.DB.ProjectByUIDTx(db.WithAuthorizedProjects(checkCtx, nil), tx, peerUID)
			if errors.Is(err, db.ErrNotFound) {
				return projectAccessDenied()
			}
			if err != nil {
				if api.IsClientCanceled(checkCtx, err) {
					return err
				}
				return errors.Join(errHostFederationAccessUnavailable, err)
			}
			fenced, err := authorizeFederationPeerHost(checkCtx, cfg, tx, HostFederationAccessRequest{Enrollment: enrollment, EnrollmentProjectUID: project.UID, Project: peer, Capability: capability, Operation: operation})
			if fenced && err != nil {
				if api.IsClientCanceled(checkCtx, err) {
					return err
				}
				return &peerFenceRejection{err: err}
			}
			if errors.Is(err, ErrHostAccessDenied) {
				return projectAccessDenied()
			}
			if errors.Is(err, ErrHostFederationAdmissionLimited) {
				return errors.Join(errHostFederationAccessUnavailable, err)
			}
			return err
		}
	}
	scopedProjectID := int64(0)
	if enrollment.ProjectID != nil {
		scopedProjectID = *enrollment.ProjectID
	}
	return federationAuthorization{
		capability: capability,
		projectUID: project.UID,
		principal: federationPrincipal{
			request:                      request,
			RelayBindingUID:              enrollment.RelayBindingUID,
			RelayProtocolVersion:         enrollment.RelayProtocolVersion,
			RelayServeDownstream:         enrollment.RelayServeDownstream,
			RelayResetEpoch:              enrollment.RelayResetEpoch,
			EnrollmentID:                 enrollment.ID,
			ScopedProjectID:              scopedProjectID,
			SpokeInstanceUID:             enrollment.SpokeInstanceUID,
			Capabilities:                 enrollment.Capabilities,
			Actor:                        enrollment.Actor,
			AllowAdoptionSnapshotAuthors: enrollment.AllowAdoptionSnapshotAuthors,
			AllowAdoptionBaseline:        enrollment.AllowAdoptionSnapshotAuthors || enrollment.AdoptionBaselineOpen,
		},
		transactionFence: transactionFence,
		peerCheck:        peerCheck,
	}, nil
}

func sanitizeNativeFederationTransactionFence(fence db.TransactionFence) db.TransactionFence {
	return func(ctx context.Context, transaction db.Transaction) error {
		err := fence(ctx, transaction)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, db.ErrNotFound):
			return ErrHostAccessDenied
		case api.IsClientCanceled(ctx, err):
			return err
		default:
			// Keep the underlying error so a transient database failure
			// (serialization failure, deadlock, lock timeout) stays
			// recognizable to the storage retry loop. Dropping it turns a
			// retryable conflict into a hard 503.
			return errors.Join(errHostFederationAccessUnavailable, err)
		}
	}
}

func composeFederationTransactionFences(first, second db.TransactionFence) db.TransactionFence {
	if first == nil {
		return second
	}
	if second == nil {
		return first
	}
	return func(ctx context.Context, transaction db.Transaction) error {
		if err := first(ctx, transaction); err != nil {
			return err
		}
		return second(ctx, transaction)
	}
}

func sanitizeFederationTransactionFence(fence db.TransactionFence) db.TransactionFence {
	if fence == nil {
		return nil
	}
	return func(ctx context.Context, transaction db.Transaction) error {
		err := fence(ctx, transaction)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, ErrHostAccessDenied):
			return errors.Join(ErrHostAccessDenied, err)
		case api.IsClientCanceled(ctx, err):
			return err
		default:
			return errors.Join(errHostFederationAccessUnavailable, err)
		}
	}
}

func federationCredentialDenied() error {
	return api.NewError(http.StatusForbidden, "auth_invalid",
		"federation credential is not currently authorized", "", nil)
}

// authorizeFederationMoveSource preserves the request's fixed project limit and
// applies the same host policy as the route. Storage has already proved and
// fenced this enrollment; its temporary context does not widen the whole batch.
func authorizeFederationMoveSource(ctx context.Context, cfg ServerConfig, transaction db.Transaction, enrollment db.FederationEnrollment, source db.Project) error {
	return authorizeSupplementalProject(ctx, cfg, transaction, HostFederationAccessRequest{
		Enrollment: enrollment, EnrollmentProjectUID: source.UID, Project: source, Capability: "push",
		Operation: federationTransportOperation("ingestFederationProjectEvents"),
	})
}

func authorizeSupplementalProject(ctx context.Context, cfg ServerConfig, transaction db.Transaction, request HostFederationAccessRequest) error {
	if decision, _ := ctx.Value(projectAccessContextKey{}).(*ProjectAccessDecision); decision != nil && decision.fixedUIDs != nil && !slices.Contains(decision.fixedUIDs, request.Project.UID) {
		return ErrHostAccessDenied
	}
	_, err := authorizeFederationPeerHost(ctx, cfg, transaction, request)
	return err
}

// authorizeFederationPeerHost applies host policy for an additional referenced project.
func authorizeFederationPeerHost(ctx context.Context, cfg ServerConfig, transaction db.Transaction, request HostFederationAccessRequest) (bool, error) {
	if cfg.HostFederationAccess == nil {
		return false, nil
	}
	if projects, restricted := db.AuthorizedProjects(ctx); restricted {
		ctx = db.WithAuthorizedProjects(ctx, append(slices.Clone(projects), request.Project.UID))
	}
	decision, err := cfg.HostFederationAccess.AuthorizeFederation(ctx, request)
	return runSupplementalFence(ctx, transaction, decision, err)
}

func authorizeFederationReference(ctx context.Context, cfg ServerConfig, principal federationPrincipal, transaction db.Transaction, grant db.FederationEnrollment, project db.Project) error {
	if cfg.AuthorizeFederationReference == nil {
		return db.ErrFederationMoveSourceUnauthorized
	}
	// The route already admitted this ingest. Authorize the peer as a
	// supplemental push without admitting a second request.
	peer := HostFederationAccessRequest{
		Enrollment: grant, EnrollmentProjectUID: project.UID, Project: project, Capability: "push",
		Operation: HostFederationOperation{ID: "authorizeFederationIssueReference", Mutation: true},
	}
	if err := authorizeSupplementalProject(ctx, cfg, transaction, peer); err != nil {
		return err
	}
	err := cfg.AuthorizeFederationReference(ctx, transaction, principal.request, peer)
	if err != nil && !errors.Is(err, ErrHostAccessDenied) && !api.IsClientCanceled(ctx, err) {
		return errors.Join(errHostFederationAccessUnavailable, err)
	}
	return err
}

// runSupplementalFence reports whether the host fence ran, so callers can
// tell a fence rejection from an access decision.
func runSupplementalFence(ctx context.Context, transaction db.Transaction, decision HostFederationAccessDecision, err error) (bool, error) {
	switch {
	case errors.Is(err, ErrHostAccessDenied):
		return false, ErrHostAccessDenied
	case errors.Is(err, ErrHostFederationAdmissionLimited):
		return false, ErrHostFederationAdmissionLimited
	case api.IsClientCanceled(ctx, err):
		return false, err
	case err != nil:
		return false, errors.Join(errHostFederationAccessUnavailable, err)
	case decision.TransactionFence == nil:
		return false, errHostFederationAccessUnavailable
	}
	return true, sanitizeFederationTransactionFence(decision.TransactionFence)(ctx, transaction)
}

// authenticateFederationMoveSources validates supplemental bearer possession.
// Invalid supplemental proofs grant nothing. Storage requires a live exact
// grant for fresh cross-project effects; acknowledged duplicates need no new
// authority. The mandatory route bearer is authenticated independently.
func authenticateFederationMoveSources(ctx context.Context, cfg ServerConfig, principal federationPrincipal, tokens map[string]string) (map[string]int64, bool, error) {
	// A composed request also carries ordinary principal authority for the
	// route. Its fence does not cover a second actor on another project.
	_, hasPrincipal := PrincipalFromContext(ctx)
	allowReference := !hasPrincipal && cfg.AuthorizeFederationReference != nil && principal.ScopedProjectID != 0
	hasReference := false
	grants := make(map[string]int64, len(tokens))
	lookupCtx := db.WithAuthorizedProjects(ctx, nil)
	for projectUID, token := range tokens {
		project, err := cfg.DB.ProjectByUID(lookupCtx, projectUID)
		if errors.Is(err, db.ErrNotFound) || (err == nil && project.DeletedAt != nil) {
			continue
		}
		if err != nil {
			return nil, false, internalAPIErrorForContext(ctx, err)
		}
		grant, err := cfg.DB.AuthorizeFederationToken(lookupCtx, token, project.ID, "push")
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, false, internalAPIErrorForContext(ctx, err)
		}
		if grant.RelayProtocolVersion != 0 || grant.SpokeInstanceUID != principal.SpokeInstanceUID {
			continue
		}
		if grant.Actor != principal.Actor && (!allowReference || grant.ProjectID == nil) {
			continue
		}
		hasReference = hasReference || grant.Actor != principal.Actor
		grants[projectUID] = grant.ID
	}
	return grants, hasReference, nil
}
