package httpd

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

// FederationPrincipal is the enrollment that authenticated a federation
// request.
type FederationPrincipal struct {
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

// FederationAuthorization is a checked federation enrollment, with the fence
// that rechecks it inside a write transaction.
type FederationAuthorization struct {
	capability       string
	principal        FederationPrincipal
	TransactionFence db.TransactionFence
	projectUID       string
	peerCheck        db.ProjectAccessTransactionCheck
}

// Principal returns the authenticated federation principal and target project
// snapshot captured when this authorization was evaluated.
func (a FederationAuthorization) Principal() FederationPrincipal {
	return a.principal
}

type federationAuthorizationContextKey struct{}

type cachedFederationAuthorization struct {
	authHeader    string
	projectID     int64
	capability    string
	operation     HostFederationOperation
	authorization FederationAuthorization
}

// AuthorizeFederationRequest authenticates a federation enrollment for one
// capability on a project and returns the authorized context.
func AuthorizeFederationRequest(
	ctx context.Context,
	cfg Config,
	authHeader string,
	projectID int64,
	capability string,
	operation HostFederationOperation,
) (context.Context, FederationPrincipal, error) {
	return AuthorizeFederationRequestForCapabilities(ctx, cfg, authHeader, projectID, []string{capability}, operation)
}

// AuthorizeFederationRequestForCapabilities accepts one of the route's explicit
// federation directions. Metadata is shared by push and pull clients for wire
// feature negotiation; the successful direction still controls its transaction
// fence and host access decision.
func AuthorizeFederationRequestForCapabilities(
	ctx context.Context,
	cfg Config,
	authHeader string,
	projectID int64,
	capabilities []string,
	operation HostFederationOperation,
) (context.Context, FederationPrincipal, error) {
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
			return ctx, FederationPrincipal{}, err
		}
	}
	ctx = withFederationProjectAuthority(ctx, authorization)
	return db.WithAdditionalTransactionFence(ctx, authorization.TransactionFence),
		authorization.principal, nil
}

func withFederationAuthorization(
	ctx context.Context,
	authHeader string,
	projectID int64,
	capability string,
	operation HostFederationOperation,
	authorization FederationAuthorization,
) context.Context {
	ctx = withFederationProjectAuthority(ctx, authorization)
	return context.WithValue(ctx, federationAuthorizationContextKey{}, cachedFederationAuthorization{
		authHeader: authHeader, projectID: projectID, capability: capability,
		operation: operation, authorization: authorization,
	})
}

func withFederationProjectAuthority(ctx context.Context, authorization FederationAuthorization) context.Context {
	projects := []string{authorization.projectUID}
	if decision, _ := ctx.Value(ProjectAccessContextKey{}).(*ProjectAccessDecision); decision != nil {
		projects = NarrowProjectUIDs(projects, decision.FixedUIDs)
		decision.Actor = authorization.principal.Actor
		decision.ProjectUIDs = projects
		decision.Targets = projects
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
) (FederationAuthorization, bool) {
	cached, ok := ctx.Value(federationAuthorizationContextKey{}).(cachedFederationAuthorization)
	// The whole operation is compared, not just its ID: a cached authorization
	// for a non-mutating call carries no transaction fence, so it must never be
	// reused by a mutating call for the same route.
	if !ok || cached.authHeader != authHeader || cached.projectID != projectID ||
		cached.capability != capability || cached.operation != operation {
		return FederationAuthorization{}, false
	}
	return cached.authorization, true
}

// EvaluateFederationRequest authenticates a federation enrollment for one
// capability on a project without changing the request context.
func EvaluateFederationRequest(
	ctx context.Context,
	cfg Config,
	authHeader string,
	projectID int64,
	capability string,
	operation HostFederationOperation,
) (FederationAuthorization, error) {
	return evaluateFederationRequestForCapabilities(ctx, cfg, authHeader, projectID, []string{capability}, operation)
}

// FederationAccessWithdrawnHint explains why a federation token may have been
// rejected without asserting a specific server-side cause.
const FederationAccessWithdrawnHint = "access was withdrawn, for example after the server was restored; run `kata federation rejoin` to back up your local database and join again"

func evaluateFederationRequestForCapabilities(
	ctx context.Context,
	cfg Config,
	authHeader string,
	projectID int64,
	capabilities []string,
	operation HostFederationOperation,
) (FederationAuthorization, error) {
	if !strings.HasPrefix(authHeader, AuthBearerPrefix) {
		return FederationAuthorization{}, api.NewError(http.StatusUnauthorized, "auth_required",
			"Authorization bearer required", "", nil)
	}
	token := strings.TrimPrefix(authHeader, AuthBearerPrefix)
	if token == "" {
		return FederationAuthorization{}, api.NewError(http.StatusUnauthorized, "auth_required",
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
			return FederationAuthorization{}, InternalAPIError(err)
		}
	}
	if capability == "" {
		return FederationAuthorization{}, api.NewError(http.StatusForbidden, "auth_invalid",
			"federation token is invalid for this project or capability", FederationAccessWithdrawnHint, nil)
	}
	var (
		project db.Project
		err     error
	)
	if _, authenticated := PrincipalFromContext(ctx); authenticated {
		project, err = ActiveProjectByID(ctx, cfg.DB, projectID)
	} else {
		// A native enrollment is itself the authenticated transport principal.
		// The outer project middleware can only supply anonymous scope before
		// this token is validated, so resolve the target first and apply the
		// enrollment actor's project boundary below.
		project, err = cfg.DB.ProjectByID(ctx, projectID)
		if errors.Is(err, db.ErrNotFound) || (err == nil && project.DeletedAt != nil) {
			err = api.NewError(http.StatusNotFound, "project_not_found", "project not found", "", nil)
		} else if err != nil {
			err = InternalAPIError(err)
		}
	}
	if err != nil {
		return FederationAuthorization{}, err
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
		return FederationAuthorization{}, InternalAPIError(err)
	}
	if !allowed {
		return FederationAuthorization{}, ProjectAccessDenied()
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
			return FederationAuthorization{}, FederationCredentialDenied()
		}
		if errors.Is(accessErr, ErrHostFederationAdmissionLimited) {
			return FederationAuthorization{}, api.NewError(http.StatusTooManyRequests,
				"admission_limited", "federation request admission is full", "", nil)
		}
		if api.IsRequestCanceled(ctx, accessErr) {
			return FederationAuthorization{}, api.NewRequestCanceledError(ctx)
		}
		if accessErr != nil {
			return FederationAuthorization{}, api.NewError(http.StatusServiceUnavailable,
				"access_unavailable", "federation credential authorization is unavailable", "", nil)
		}
		if operation.Mutation && decision.TransactionFence == nil {
			return FederationAuthorization{}, api.NewError(http.StatusServiceUnavailable,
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
			if decision, _ := checkCtx.Value(ProjectAccessContextKey{}).(*ProjectAccessDecision); decision != nil && decision.FixedUIDs != nil && !slices.Contains(decision.FixedUIDs, peerUID) {
				return ProjectAccessDenied()
			}
			if err := cfg.DB.ProjectAccessTransactionFence(enrollment.Actor, []string{peerUID})(checkCtx, tx); err != nil {
				if errors.Is(err, db.ErrNotFound) {
					return ProjectAccessDenied()
				}
				if api.IsRequestCanceled(checkCtx, err) {
					return err
				}
				return errors.Join(ErrHostFederationAccessUnavailable, err)
			}
			peer, err := cfg.DB.ProjectByUIDTx(db.WithAuthorizedProjects(checkCtx, nil), tx, peerUID)
			if errors.Is(err, db.ErrNotFound) {
				return ProjectAccessDenied()
			}
			if err != nil {
				if api.IsRequestCanceled(checkCtx, err) {
					return err
				}
				return errors.Join(ErrHostFederationAccessUnavailable, err)
			}
			fenced, err := authorizeFederationPeerHost(checkCtx, cfg, tx, HostFederationAccessRequest{Enrollment: enrollment, EnrollmentProjectUID: project.UID, Project: peer, Capability: capability, Operation: operation})
			if fenced && err != nil {
				return &peerFenceRejection{err: err}
			}
			if errors.Is(err, ErrHostAccessDenied) {
				return ProjectAccessDenied()
			}
			if errors.Is(err, ErrHostFederationAdmissionLimited) {
				return errors.Join(ErrHostFederationAccessUnavailable, err)
			}
			return err
		}
	}
	scopedProjectID := int64(0)
	if enrollment.ProjectID != nil {
		scopedProjectID = *enrollment.ProjectID
	}
	return FederationAuthorization{
		capability: capability,
		projectUID: project.UID,
		principal: FederationPrincipal{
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
		TransactionFence: transactionFence,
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
		case api.IsRequestCanceled(ctx, err):
			return err
		default:
			// Keep the underlying error so a transient database failure
			// (serialization failure, deadlock, lock timeout) stays
			// recognizable to the storage retry loop. Dropping it turns a
			// retryable conflict into a hard 503.
			return errors.Join(ErrHostFederationAccessUnavailable, err)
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
		case api.IsRequestCanceled(ctx, err):
			return err
		default:
			return errors.Join(ErrHostFederationAccessUnavailable, err)
		}
	}
}

// FederationCredentialDenied is the API error for a federation credential that
// is not authorized.
func FederationCredentialDenied() error {
	return api.NewError(http.StatusForbidden, "auth_invalid",
		"federation credential is not currently authorized", "", nil)
}

// AuthorizeFederationMoveSource preserves the request's fixed project limit and
// applies the same host policy as the route. Storage has already proved and
// fenced this enrollment; its temporary context does not widen the whole batch.
func AuthorizeFederationMoveSource(ctx context.Context, cfg Config, transaction db.Transaction, enrollment db.FederationEnrollment, source db.Project) error {
	return authorizeSupplementalProject(ctx, cfg, transaction, HostFederationAccessRequest{
		Enrollment: enrollment, EnrollmentProjectUID: source.UID, Project: source, Capability: "push",
		Operation: FederationTransportOperation("ingestFederationProjectEvents"),
	})
}

func authorizeSupplementalProject(ctx context.Context, cfg Config, transaction db.Transaction, request HostFederationAccessRequest) error {
	if decision, _ := ctx.Value(ProjectAccessContextKey{}).(*ProjectAccessDecision); decision != nil && decision.FixedUIDs != nil && !slices.Contains(decision.FixedUIDs, request.Project.UID) {
		return ErrHostAccessDenied
	}
	_, err := authorizeFederationPeerHost(ctx, cfg, transaction, request)
	return err
}

// authorizeFederationPeerHost applies host policy for an additional referenced project.
func authorizeFederationPeerHost(ctx context.Context, cfg Config, transaction db.Transaction, request HostFederationAccessRequest) (bool, error) {
	if cfg.HostFederationAccess == nil {
		return false, nil
	}
	if projects, restricted := db.AuthorizedProjects(ctx); restricted {
		ctx = db.WithAuthorizedProjects(ctx, append(slices.Clone(projects), request.Project.UID))
	}
	decision, err := cfg.HostFederationAccess.AuthorizeFederation(ctx, request)
	return runSupplementalFence(ctx, transaction, decision, err)
}

// AuthorizeFederationReference asks the host whether principal may refer to a
// project that grant covers.
func AuthorizeFederationReference(ctx context.Context, cfg Config, principal FederationPrincipal, transaction db.Transaction, grant db.FederationEnrollment, project db.Project) error {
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
	if err != nil && !errors.Is(err, ErrHostAccessDenied) && !api.IsRequestCanceled(ctx, err) {
		return errors.Join(ErrHostFederationAccessUnavailable, err)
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
	case api.IsRequestCanceled(ctx, err):
		return false, err
	case err != nil:
		return false, errors.Join(ErrHostFederationAccessUnavailable, err)
	case decision.TransactionFence == nil:
		return false, ErrHostFederationAccessUnavailable
	}
	return true, sanitizeFederationTransactionFence(decision.TransactionFence)(ctx, transaction)
}

// AuthenticateFederationMoveSources validates supplemental bearer possession.
// Invalid supplemental proofs grant nothing. Storage requires a live exact
// grant for fresh cross-project effects; acknowledged duplicates need no new
// authority. The mandatory route bearer is authenticated independently.
func AuthenticateFederationMoveSources(ctx context.Context, cfg Config, principal FederationPrincipal, tokens map[string]string) (map[string]int64, bool, error) {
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
			return nil, false, InternalAPIError(err)
		}
		grant, err := cfg.DB.AuthorizeFederationToken(lookupCtx, token, project.ID, "push")
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, false, InternalAPIError(err)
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
