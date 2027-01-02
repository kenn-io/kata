package httpd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

// ProjectAccessContextKey holds the *ProjectAccessDecision of a request.
type ProjectAccessContextKey struct{}

// ProjectHostedContextKey marks a request to a server that a mounting
// application hosts.
type ProjectHostedContextKey struct{}
type projectTrustedCallerContextKey struct{}

// ProjectAccessDecision records the principal and policy epoch admitted for a
// request. Native transactions recheck every resolved target under the policy
// lock; readers discard a response if the caller lost an admitted project or
// an admitted issue moved out of the admitted projects.
type ProjectAccessDecision struct {
	ProjectUIDs    []string
	PolicyRevision int64
	Actor          string
	Targets        []string
	Store          db.Storage
	Owner          bool
	FixedUIDs      []string
	released       bool
	// streamCursor is the last event id an event stream has processed, starting
	// at the high-water mark read before admission. A project whose lifecycle
	// event follows it is new to the stream and still has that event to deliver.
	streamCursor int64
	// urlProjectID and urlProjectUID name the project a request was admitted
	// for alone; see hostAccessRule.URLProjectAuthority.
	urlProjectID  int64
	urlProjectUID string
}

// ReleaseProjectAccess marks the request's page as already authorized, so the
// response check does not authorize it again. Only an already-authorized
// empty page may bypass the response check.
func ReleaseProjectAccess(ctx context.Context) {
	if decision, _ := ctx.Value(ProjectAccessContextKey{}).(*ProjectAccessDecision); decision != nil {
		decision.released = true
	}
}

// AdvanceProjectAccessStreamCursor records that the stream has delivered every
// event through id.
func AdvanceProjectAccessStreamCursor(ctx context.Context, id int64) {
	decision, _ := ctx.Value(ProjectAccessContextKey{}).(*ProjectAccessDecision)
	if decision != nil && id > decision.streamCursor {
		decision.streamCursor = id
	}
}

// ProjectOwnerAuthority reports whether the caller has the daemon owner's
// authority over every project.
func ProjectOwnerAuthority(ctx context.Context) bool {
	p, ok := PrincipalFromContext(ctx)
	if !ok {
		hosted, _ := ctx.Value(ProjectHostedContextKey{}).(bool)
		trustedCaller, _ := ctx.Value(projectTrustedCallerContextKey{}).(bool)
		return !hosted && (trustedCaller || OwnerLocalTransport(ctx)) && !InsecureReadonlyRequest(ctx) && !UnauthenticatedPrivateNetworkRequest(ctx)
	}
	return p.Kind == PrincipalBootstrap || p.Kind == PrincipalStaticToken || p.Kind == PrincipalWebLocal
}

// eventStreamRequest reports the SSE route on the direct path and on the
// daemon switcher's gateway path, where the local target serves it in-process.
func eventStreamRequest(r *http.Request) bool {
	return r.URL.Path == PathEventsStreamPath || r.URL.Path == WebDaemonProxyPrefix+PathEventsStreamPath
}

// ProjectDiagnosticOwnerAuthority reports whether the caller may read
// diagnostics that only the owner sees.
func ProjectDiagnosticOwnerAuthority(ctx context.Context) bool {
	principal, authenticated := PrincipalFromContext(ctx)
	return ProjectOwnerAuthority(ctx) && (!authenticated || principal.Kind == PrincipalBootstrap || principal.Kind == PrincipalStaticToken)
}

// ProjectAccessDenied is the not-found error that hides a project from a
// caller who may not read it.
func ProjectAccessDenied() error {
	return api.NewError(http.StatusNotFound, "not_found", "resource not found", "", nil)
}

// restrictedProjectLookup reports whether the caller sees only part of the
// catalog: a mounted host, an issue-scoped credential, or a project policy or
// scope header that narrows what the principal may select.
func restrictedProjectLookup(ctx context.Context) bool {
	if _, mounted := ctx.Value(HostAccessStateContextKey{}).(*HostAccessState); mounted || IssueScopeFromContext(ctx) != nil {
		return true
	}
	decision, _ := ctx.Value(ProjectAccessContextKey{}).(*ProjectAccessDecision)
	return decision != nil && (!decision.Owner || decision.FixedUIDs != nil)
}

// HideMissingProject gives a missing project the same response as a project
// the caller cannot access, so a restricted lookup cannot reveal which names exist.
func HideMissingProject(ctx context.Context, err error) error {
	if apiErr, ok := errors.AsType[*api.APIError](err); ok && apiErr.Status == http.StatusNotFound && restrictedProjectLookup(ctx) {
		return ProjectAccessDenied()
	}
	return err
}

// AuthorizeProjectTarget refuses a project outside the request's project
// access.
func AuthorizeProjectTarget(ctx context.Context, projectUID string) error {
	decision, _ := ctx.Value(ProjectAccessContextKey{}).(*ProjectAccessDecision)
	if decision == nil || decision.Owner && decision.FixedUIDs == nil {
		return nil
	}
	if !slices.Contains(decision.ProjectUIDs, projectUID) {
		return ProjectAccessDenied()
	}
	if !slices.Contains(decision.Targets, projectUID) {
		decision.Targets = append(decision.Targets, projectUID)
	}
	return nil
}

// RecordProjectAccessCatalogMutation admits a project this request created or
// restored so later steps of the same request can address it.
func RecordProjectAccessCatalogMutation(ctx context.Context, projectUID string) {
	decision, _ := ctx.Value(ProjectAccessContextKey{}).(*ProjectAccessDecision)
	if decision == nil || decision.Owner || decision.FixedUIDs != nil {
		return
	}
	if projectUID != "" && !slices.Contains(decision.ProjectUIDs, projectUID) {
		decision.ProjectUIDs = append(decision.ProjectUIDs, projectUID)
	}
}

// AccessibleProjectUIDs returns the projects actor may select under the
// current policy. Anonymous reads retain only explicitly unrestricted
// projects; missing proxy identity never borrows another actor's teams.
func AccessibleProjectUIDs(ctx context.Context, store db.Storage, actor string) ([]string, error) {
	var (
		uids []string
		err  error
	)
	if actor != "" {
		uids, err = store.AccessibleProjectUIDs(ctx, actor)
	} else {
		uids, err = store.AnonymousAccessibleProjectUIDs(db.WithAuthorizedProjects(ctx, nil))
	}
	if err != nil {
		return nil, fmt.Errorf("reading accessible projects: %w", err)
	}
	if uids == nil {
		uids = []string{}
	}
	return uids, nil
}

// admitURLProject admits the request with the anonymous decision for the
// project with projectID alone: that project when anonymous reads may select
// it, otherwise none.
func (d *ProjectAccessDecision) admitURLProject(ctx context.Context, projectID int64) error {
	projectUID, accessible, err := d.Store.AnonymousProjectAccess(ctx, projectID)
	if err != nil {
		return fmt.Errorf("reading anonymous project access: %w", err)
	}
	d.urlProjectID, d.urlProjectUID = projectID, projectUID
	d.ProjectUIDs = []string{}
	if accessible {
		d.ProjectUIDs = []string{projectUID}
	}
	return nil
}

// selectableProjectUIDs returns the projects the decision's actor may select
// under the current policy. A request admitted for its URL project alone, and
// still holding no other project, rechecks only that project, even one that
// did not exist at admission; its release then also holds exposed issues to
// that project.
func (d *ProjectAccessDecision) selectableProjectUIDs(ctx context.Context) ([]string, error) {
	if d.urlProjectID == 0 || slices.ContainsFunc(d.ProjectUIDs, func(uid string) bool { return uid != d.urlProjectUID }) {
		return AccessibleProjectUIDs(ctx, d.Store, d.Actor)
	}
	if d.Actor == "" {
		projectUID, allowed, err := d.Store.AnonymousProjectAccess(ctx, d.urlProjectID)
		if err != nil {
			return nil, fmt.Errorf("reading anonymous project access: %w", err)
		}
		if !allowed || (d.urlProjectUID != "" && projectUID != d.urlProjectUID) {
			return []string{}, nil
		}
		return []string{projectUID}, nil
	}
	if d.urlProjectUID == "" {
		return []string{}, nil
	}
	allowed, err := d.Store.ProjectAccessibleToActor(ctx, d.Actor, d.urlProjectUID)
	if err != nil {
		return nil, fmt.Errorf("reading project access: %w", err)
	}
	if !allowed {
		return []string{}, nil
	}
	return []string{d.urlProjectUID}, nil
}

// refresh re-reads the caller's projects after the policy revision moved. It
// reports kept=false when the caller lost a project admitted for this request;
// otherwise the decision adopts the current set and returns the projects it
// gained, so projects created or restored since admission become selectable.
// The revision is read before the project list so a policy change between the
// two reads surfaces on the next refresh instead of hiding behind the newer
// revision.
func (d *ProjectAccessDecision) refresh(ctx context.Context) (gained []string, kept, changed bool, err error) {
	return d.RefreshProjects(ctx, true)
}

// RefreshProjects can adopt a narrowed catalog for durable subscriptions, whose
// stored selection is resolved separately instead of admitting every project.
func (d *ProjectAccessDecision) RefreshProjects(ctx context.Context, rejectLoss bool) (gained []string, kept, changed bool, err error) {
	if d.Owner && d.FixedUIDs == nil {
		return nil, true, false, nil
	}
	revision, err := d.Store.ProjectAccessRevision(ctx)
	if err != nil {
		return nil, false, false, fmt.Errorf("reading project access revision: %w", err)
	}
	if revision == d.PolicyRevision {
		return nil, true, false, nil
	}
	accessible := slices.Clone(d.FixedUIDs)
	if !d.Owner {
		accessible, err = d.selectableProjectUIDs(ctx)
		if err != nil {
			return nil, false, true, err
		}
		accessible = NarrowProjectUIDs(accessible, d.FixedUIDs)
	}
	if rejectLoss {
		for _, projectUID := range d.ProjectUIDs {
			if slices.Contains(accessible, projectUID) {
				continue
			}
			// A project this request merged or purged away is gone for everyone;
			// only an existing project the caller can no longer see is a loss.
			if _, err := d.Store.ProjectByUID(ctx, projectUID); errors.Is(err, db.ErrNotFound) {
				continue
			} else if err != nil {
				return nil, false, true, fmt.Errorf("resolving admitted project %s: %w", projectUID, err)
			}
			return nil, false, true, nil
		}
	}
	for _, projectUID := range accessible {
		if !slices.Contains(d.ProjectUIDs, projectUID) {
			gained = append(gained, projectUID)
		}
	}
	d.ProjectUIDs = accessible
	d.PolicyRevision = revision
	return gained, true, true, nil
}

func withProjectAuthorization(logger *slog.Logger, store db.Storage, hosted, trustedCaller bool, transportRoutes selfAuthenticatedRouteMatcher, noProjectRoutes noProjectDataRouteMatcher, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), ProjectHostedContextKey{}, hosted))
		r = r.WithContext(context.WithValue(r.Context(), projectTrustedCallerContextKey{}, trustedCaller && !hosted))
		principal, authenticated := PrincipalFromContext(r.Context())
		// Reject malformed host identity before querying native actor policy;
		// the Huma host middleware applies the same authentication contract.
		if hosted && authenticated && !ValidHostPrincipal(principal) {
			api.WriteEnvelope(w, http.StatusUnauthorized, "authentication_required", "authentication required")
			return
		}
		if strings.HasPrefix(r.URL.Path, "/debug/pprof/") && !ProjectDiagnosticOwnerAuthority(r.Context()) {
			api.WriteEnvelope(w, http.StatusNotFound, "not_found", "resource not found")
			return
		}
		fixedUIDs, scopeErr := requestProjectScope(logger, r, store)
		if scopeErr != nil {
			api.WriteEnvelope(w, scopeErr.Status, scopeErr.Code, scopeErr.Message)
			return
		}
		owner := ProjectOwnerAuthority(r.Context())
		if owner && fixedUIDs == nil && !transportRoutes.matches(r) {
			next.ServeHTTP(w, r)
			return
		}
		if store == nil || (!strings.HasPrefix(r.URL.Path, "/api/") && !strings.HasPrefix(r.URL.Path, "/openapi.")) {
			next.ServeHTTP(w, r)
			return
		}
		if noProjectRoutes.matches(r) {
			next.ServeHTTP(w, r)
			return
		}
		decision := &ProjectAccessDecision{Actor: principal.Actor, Store: store, Owner: owner, FixedUIDs: fixedUIDs}
		var err error
		eventStream := eventStreamRequest(r)
		if eventStream && !owner {
			// Read before the policy so a project created during admission is
			// either admitted now or recognized later as new to the stream.
			decision.streamCursor, err = store.MaxEventID(r.Context())
			if err != nil {
				writeProjectAuthorizationError(logger, w, r, "read event cursor", err)
				return
			}
		}
		revision, err := store.ProjectAccessRevision(r.Context())
		if err != nil {
			writeProjectAuthorizationError(logger, w, r, "read project access revision", err)
			return
		}
		decision.PolicyRevision = revision
		urlProjectID := transportRoutes.match(r).urlProjectID
		switch {
		case owner:
			// Transport handlers resolve their credentials after dispatch, but an
			// owner principal already present here must retain the same unrestricted
			// project selection as every other route.
			decision.ProjectUIDs = nil
		case !authenticated && urlProjectID != 0:
			// The handler authorizes its credential against this project and
			// narrows the request to it, so until then only this project's
			// anonymous decision applies.
			err = decision.admitURLProject(r.Context(), urlProjectID)
		default:
			decision.ProjectUIDs, err = AccessibleProjectUIDs(r.Context(), store, principal.Actor)
		}
		if err != nil {
			writeProjectAuthorizationError(logger, w, r, "admit projects", err)
			return
		}
		decision.ProjectUIDs = NarrowProjectUIDs(decision.ProjectUIDs, fixedUIDs)
		ctx := context.WithValue(r.Context(), ProjectAccessContextKey{}, decision)
		ctx = db.WithAuthorizedProjects(ctx, decision.ProjectUIDs)
		if UnauthenticatedPrivateNetworkRequest(ctx) {
			ctx = db.WithUnrestrictedProjectWrites(ctx)
		}
		if principal.Scope != nil {
			if err := AuthorizeProjectTarget(ctx, principal.Scope.ProjectUID); err != nil {
				api.WriteEnvelope(w, http.StatusNotFound, "not_found", "resource not found")
				return
			}
		}
		ctx = db.WithAdditionalTransactionFence(ctx, func(fenceCtx context.Context, tx db.Transaction) error {
			if decision.Owner || len(decision.Targets) == 0 {
				return nil
			}
			err := store.ProjectAccessTransactionFence(decision.Actor, decision.Targets)(fenceCtx, tx)
			if errors.Is(err, db.ErrNotFound) {
				return ProjectAccessDenied()
			}
			return err
		})
		ctx = db.WithProjectAccessTransactionCheck(ctx, func(
			checkCtx context.Context, tx db.Transaction, projectUID string,
		) error {
			if decision.FixedUIDs != nil && !slices.Contains(decision.FixedUIDs, projectUID) {
				return ProjectAccessDenied()
			}
			if decision.Owner {
				return nil
			}
			err := store.ProjectAccessTransactionFence(decision.Actor, []string{projectUID})(checkCtx, tx)
			if errors.Is(err, db.ErrNotFound) {
				return ProjectAccessDenied()
			}
			return err
		})
		r = r.WithContext(ctx)
		if eventStream {
			// The stream revalidates authority before every frame itself and
			// needs a flushing writer, which the buffered response cannot offer.
			next.ServeHTTP(w, r)
			return
		}
		// Every issue a store reader returns to this request is recorded once
		// here, whichever authorization layer or handler asked for it. A stream
		// rechecks each frame instead, so it keeps no registry for its lifetime.
		ctx = db.WithExposedIssues(ctx)
		r = r.WithContext(ctx)
		response := newBufferedScopedResponse(w)
		defer func() { _ = response.close() }()
		next.ServeHTTP(response, r)
		if err := response.prepare(); err != nil {
			writeAuthorizationInternalError(logger, w, r, "prepare project response", err)
			return
		}
		// A canceled-request error response carries no protected data; emit
		// the cancellation envelope without running a doomed revision query on
		// the already-canceled context.
		if api.IsRequestCanceledContext(ctx) && response.status == api.NewRequestCanceledError(ctx).Status {
			api.WriteRequestCanceled(ctx, w)
			return
		}
		// One rule for every response: the caller must still hold each project
		// admitted for the request, and each issue a store reader returned to
		// it must still sit in one of those projects. A write that committed
		// stays committed even when its response is withheld; unrelated policy
		// and catalog changes leave the response intact.
		if err := decision.RevalidateRelease(ctx); err != nil {
			var apiErr *api.APIError
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
				api.WriteEnvelope(w, http.StatusNotFound, "not_found", "resource not found")
				return
			}
			if api.IsRequestCanceled(ctx, err) {
				if response.status < http.StatusInternalServerError {
					api.WriteRequestCanceled(ctx, w)
				} else {
					api.WriteEnvelope(w, http.StatusInternalServerError, "internal", "internal error")
				}
				return
			}
			writeAuthorizationInternalError(logger, w, r, "revalidate project response", err)
			return
		}
		response.writeTo(w)
	})
}

func writeProjectAuthorizationError(logger *slog.Logger, w http.ResponseWriter, r *http.Request, operation string, err error) {
	if api.IsRequestCanceled(r.Context(), err) {
		api.WriteRequestCanceled(r.Context(), w)
		return
	}
	writeAuthorizationInternalError(logger, w, r, operation, err)
}

// RevalidateRelease rechecks the decision before the response is sent.
func (d *ProjectAccessDecision) RevalidateRelease(ctx context.Context) error {
	if d.released || (d.Owner && d.FixedUIDs == nil) {
		return nil
	}
	_, kept, changed, err := d.refresh(ctx)
	if err != nil {
		return err
	}
	if !kept {
		return ProjectAccessDenied()
	}
	if !changed {
		return nil
	}
	// Policy changes and issue moves both advance the revision. Re-read each
	// exposed issue without a project filter: one this request purged is gone
	// for everyone, while one that now sits outside the refreshed project set
	// has moved away from the caller.
	unrestricted := db.WithAuthorizedProjects(ctx, nil)
	for _, issueID := range db.ExposedIssues(ctx) {
		issue, err := d.Store.IssueByID(unrestricted, issueID)
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("rechecking exposed issue %d: %w", issueID, err)
		}
		if !slices.Contains(d.ProjectUIDs, issue.ProjectUID) {
			return ProjectAccessDenied()
		}
	}
	return nil
}

func withProjectOperationAuthorization(humaAPI huma.API, store db.Storage) {
	humaAPI.UseMiddleware(func(ctx huma.Context, next func(huma.Context)) {
		op := ctx.Operation()
		if op == nil {
			writeHostAccessError(ctx, 404, "not_found", "resource not found")
			return
		}
		policy, known := LookupHostOperationPolicy(op.OperationID)
		if !known {
			writeHostAccessError(ctx, 404, "not_found", "resource not found")
			return
		}
		// Enrollment handlers own their narrow transport authentication. Ordinary
		// user credentials still carry this request's project query boundary.
		if _, authenticated := PrincipalFromContext(ctx.Context()); !authenticated && hostAccessRuleFor(op.OperationID).SelfAuthenticated {
			next(ctx)
			return
		}
		// Project administration, destructive maintenance and issue sync follow
		// project access; the selectors below fence every project they name.
		// Token, team and federation administration grant or route authority
		// beyond one project, so they stay with the daemon owner.
		ownerOnly := policy.Kind == hostOperationTokenAdministration || op.OperationID == "getFederationStatus" || op.OperationID == "listFederationEnrollments" || op.OperationID == "revokeFederationEnrollment" || op.OperationID == "setFederationSpokeName" || op.OperationID == "clearFederationSpokeName" || op.OperationID == "createFederationReplica" || op.OperationID == "disconnectFederationBridge" || op.OperationID == "connectFederationBridge" || op.OperationID == "getFederationBridgeStatus" || op.OperationID == "repinFederationRootKey"
		principal, authenticated := PrincipalFromContext(ctx.Context())
		// A mounting host adjudicates its administrative capabilities through
		// HostAccess. Native project selection/fences still intersect that grant.
		hosted, _ := ctx.Context().Value(ProjectHostedContextKey{}).(bool)
		hostPrincipal := hosted && authenticated && ValidHostPrincipal(principal)
		if !ProjectOwnerAuthority(ctx.Context()) && !hostPrincipal && ownerOnly {
			writeHostAccessError(ctx, 404, "not_found", "resource not found")
			return
		}
		id, valid := positiveProjectID(ctx.Param("project_id"))
		if !valid {
			id, valid = positiveProjectID(ctx.Query("project_id"))
		}
		if valid {
			project, err := store.ProjectByID(ctx.Context(), id)
			if err != nil {
				if api.IsRequestCanceled(ctx.Context(), err) {
					canceled := api.NewRequestCanceledError(ctx.Context())
					writeHostAccessError(ctx, canceled.Status, canceled.Code, canceled.Message)
					return
				}
				writeHostAccessError(ctx, 404, "not_found", "resource not found")
				return
			}
			if AuthorizeProjectTarget(ctx.Context(), project.UID) != nil {
				writeHostAccessError(ctx, 404, "not_found", "resource not found")
				return
			}
		}
		if uid := ctx.Query("project_uid"); uid != "" {
			if err := AuthorizeProjectTarget(ctx.Context(), uid); err != nil {
				writeHostAccessError(ctx, 404, "not_found", "resource not found")
				return
			}
		}
		next(ctx)
	})
}

// ProjectPolicyHidesProjects reports whether project policy or a token scope
// hides any project from the request principal. A principal that sees every
// project carries the same authority it had before project policy existed.
func ProjectPolicyHidesProjects(ctx context.Context) (bool, error) {
	decision, _ := ctx.Value(ProjectAccessContextKey{}).(*ProjectAccessDecision)
	if decision == nil {
		_, restricted := db.AuthorizedProjects(ctx)
		return restricted, nil
	}
	if decision.Owner && decision.FixedUIDs == nil {
		return false, nil
	}
	if principal, _ := PrincipalFromContext(ctx); principal.Scope != nil {
		return true, nil
	}
	projects, err := decision.Store.ListProjectsIncludingArchived(db.WithAuthorizedProjects(ctx, nil))
	if err != nil {
		return false, fmt.Errorf("list projects for gateway authority: %w", err)
	}
	for _, project := range projects {
		if !slices.Contains(decision.ProjectUIDs, project.UID) {
			return true, nil
		}
	}
	return false, nil
}

// DocbankLinkForbiddenError reports that the caller cannot link existing
// Docbank files or write raw attachment references because their grant does
// not cover every project on this daemon.
func DocbankLinkForbiddenError() error {
	return api.NewError(
		http.StatusForbidden,
		"docbank_link_forbidden",
		"linking existing Docbank files requires access to every project on this daemon",
		"upload a new attachment with `kata docbank attachments add` instead",
		nil,
	)
}

// AuthorizeDocbankVaultReference checks whether the caller may create a new
// reference to an existing Docbank file or version (via attachments/links or
// non-null attachment.* metadata). Because one Docbank vault is shared across
// the daemon without per-issue or per-project ACLs, issue-scoped credentials,
// explicit X-Kata-Project-Scope requests, and callers hidden from any project
// are refused. Non-owner full-access callers receive a transaction fence that
// rechecks all-project visibility under the policy lock before committing.
func AuthorizeDocbankVaultReference(ctx context.Context, store db.Storage) (context.Context, error) {
	if IssueScopeFromContext(ctx) != nil {
		return ctx, api.NewError(
			http.StatusForbidden,
			"scoped_operation_forbidden",
			"operation is not available to an issue-scoped credential",
			"",
			nil,
		)
	}
	decision, _ := ctx.Value(ProjectAccessContextKey{}).(*ProjectAccessDecision)
	if decision != nil && decision.FixedUIDs != nil {
		return ctx, DocbankLinkForbiddenError()
	}
	if decision != nil && !decision.Owner {
		if err := AuthorizeActorAllProjects(ctx, store, decision.Actor); err != nil {
			return ctx, err
		}
		if store != nil {
			actor := decision.Actor
			ctx = db.WithAdditionalTransactionFence(ctx, func(fenceCtx context.Context, tx db.Transaction) error {
				err := store.AllProjectsAccessTransactionFence(actor)(fenceCtx, tx)
				if errors.Is(err, db.ErrNotFound) {
					return DocbankLinkForbiddenError()
				}
				return err
			})
		}
		return ctx, nil
	}
	hides, err := ProjectPolicyHidesProjects(ctx)
	if err != nil {
		return ctx, InternalAPIError(err)
	}
	if hides {
		return ctx, DocbankLinkForbiddenError()
	}
	return ctx, nil
}

// AuthorizeActorAllProjects checks whether actor can see every project on this
// daemon (including archived projects) in a single atomic storage query.
func AuthorizeActorAllProjects(ctx context.Context, store db.Storage, actor string) error {
	if store == nil {
		return nil
	}
	allowed, err := store.AllProjectsAccessibleToActor(ctx, actor)
	if err != nil {
		return InternalAPIError(err)
	}
	if !allowed {
		return DocbankLinkForbiddenError()
	}
	return nil
}

// DocbankLinkProjectsChangedError reports that the daemon's project catalog
// changed between host approval and transaction commit so the caller can retry.
func DocbankLinkProjectsChangedError() error {
	return api.NewError(
		http.StatusConflict,
		"docbank_link_projects_changed",
		"projects changed while authorizing Docbank link",
		"retry the link request",
		nil,
	)
}

// AuthorizeFederatedDocbankLink checks whether a federated attachment link
// request may resolve files from the daemon's Docbank vault. The enrollment
// actor, any forwarded X-Kata-Project-Scope limit, and any embedding host's
// FederationAccessController must approve every non-system project (active or
// archived) on this daemon outside any database transaction. The returned
// context carries a transaction fence that rechecks native visibility and the
// approved project set (including the target project) under the project-access
// lock before running the collected host transaction fences—never calling
// AuthorizeFederation while a transaction is open.
func AuthorizeFederatedDocbankLink(ctx context.Context, cfg Config, fed FederationPrincipal) (context.Context, error) {
	if err := AuthorizeActorAllProjects(ctx, cfg.DB, fed.Actor); err != nil {
		return ctx, err
	}
	if cfg.DB == nil {
		return ctx, nil
	}
	decision, _ := ctx.Value(ProjectAccessContextKey{}).(*ProjectAccessDecision)
	var (
		approved  map[string]db.Project
		peerFence db.TransactionFence
	)
	if (decision != nil && decision.FixedUIDs != nil) || cfg.HostFederationAccess != nil {
		projects, err := cfg.DB.ListProjectsIncludingArchived(db.WithAuthorizedProjects(ctx, nil))
		if err != nil {
			return ctx, InternalAPIError(err)
		}
		if decision != nil && decision.FixedUIDs != nil {
			for _, project := range projects {
				if !slices.Contains(decision.FixedUIDs, project.UID) {
					return ctx, DocbankLinkForbiddenError()
				}
			}
		}
		if cfg.HostFederationAccess != nil {
			approved = make(map[string]db.Project, len(projects))
			approved[fed.request.Project.UID] = fed.request.Project
			foundTarget := false
			for _, project := range projects {
				if project.UID == fed.request.Project.UID {
					foundTarget = true
					if !sameProjectForHostAuth(fed.request.Project, project) {
						return ctx, DocbankLinkProjectsChangedError()
					}
					continue
				}
				peerCtx := ctx
				if authorized, restricted := db.AuthorizedProjects(ctx); restricted {
					peerCtx = db.WithAuthorizedProjects(ctx, append(slices.Clone(authorized), project.UID))
				}
				peerReq := fed.request
				peerReq.Project = project
				hostDecision, accessErr := cfg.HostFederationAccess.AuthorizeFederation(peerCtx, peerReq)
				if errors.Is(accessErr, ErrHostAccessDenied) {
					return ctx, FederationCredentialDenied()
				}
				if errors.Is(accessErr, ErrHostFederationAdmissionLimited) {
					return ctx, api.NewError(http.StatusTooManyRequests,
						"admission_limited", "federation request admission is full", "", nil)
				}
				if api.IsRequestCanceled(ctx, accessErr) {
					return ctx, api.NewRequestCanceledError(ctx)
				}
				if accessErr != nil {
					return ctx, api.NewError(http.StatusServiceUnavailable,
						"access_unavailable", "federation credential authorization is unavailable", "", nil)
				}
				if peerReq.Operation.Mutation && hostDecision.TransactionFence == nil {
					return ctx, api.NewError(http.StatusServiceUnavailable,
						"access_unavailable", "federation transaction access decision unavailable", "", nil)
				}
				approved[project.UID] = project
				peerFence = composeFederationTransactionFences(peerFence, sanitizeFederationTransactionFence(hostDecision.TransactionFence))
			}
			if !foundTarget {
				return ctx, DocbankLinkProjectsChangedError()
			}
		}
	}
	linkFence := func(fenceCtx context.Context, tx db.Transaction) error {
		if err := cfg.DB.AllProjectsAccessTransactionFence(fed.Actor)(fenceCtx, tx); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return DocbankLinkForbiddenError()
			}
			return err
		}
		liveDecision, _ := fenceCtx.Value(ProjectAccessContextKey{}).(*ProjectAccessDecision)
		if (liveDecision == nil || liveDecision.FixedUIDs == nil) && cfg.HostFederationAccess == nil {
			return nil
		}
		liveProjects, err := cfg.DB.ListProjectsIncludingArchivedTx(db.WithAuthorizedProjects(fenceCtx, nil), tx)
		if err != nil {
			return err
		}
		if liveDecision != nil && liveDecision.FixedUIDs != nil {
			for _, project := range liveProjects {
				if !slices.Contains(liveDecision.FixedUIDs, project.UID) {
					return DocbankLinkForbiddenError()
				}
			}
		}
		if cfg.HostFederationAccess == nil {
			return nil
		}
		if len(liveProjects) != len(approved) {
			return DocbankLinkProjectsChangedError()
		}
		for _, project := range liveProjects {
			prev, ok := approved[project.UID]
			if !ok || !sameProjectForHostAuth(prev, project) {
				return DocbankLinkProjectsChangedError()
			}
		}
		if peerFence != nil {
			return peerFence(fenceCtx, tx)
		}
		return nil
	}
	return db.WithAdditionalTransactionFence(ctx, linkFence), nil
}

// sameProjectForHostAuth compares only the project fields exposed to embedding
// hosts on kata.Project (identity, name, and active/archived state), so routine
// project metadata edits do not spuriously reject in-flight Docbank links.
func sameProjectForHostAuth(a, b db.Project) bool {
	return a.ID == b.ID &&
		a.UID == b.UID &&
		a.Name == b.Name &&
		(a.DeletedAt == nil) == (b.DeletedAt == nil)
}
