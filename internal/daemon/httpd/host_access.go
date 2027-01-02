package httpd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

// ErrHostAccessDenied is the private adapter sentinel for a host decision that
// must not disclose resource existence.
var ErrHostAccessDenied = errors.New("host access denied")

// HostOperation is the internal representation passed through the public
// service adapter.
type HostOperation struct {
	ID          string
	Method      string
	Path        string
	PathParams  map[string]string
	ProjectIDs  []int64
	ProjectUIDs []string
	AllProjects bool
	Policy      HostOperationPolicy
}

// HostAccessRequest contains only generic request identity and route facts.
type HostAccessRequest struct {
	Subject   string
	Actor     string
	Operation HostOperation
}

// HostAccessDecision contains optional long-lived authorization state.
type HostAccessDecision struct {
	Revalidate       func(context.Context) error
	TransactionFence db.TransactionFence
}

// HostAccessController is implemented by the public package adapter.
type HostAccessController interface {
	Authorize(context.Context, HostAccessRequest) (HostAccessDecision, error)
}

// HostAccessStateContextKey holds the *HostAccessState of a request that a
// mounting application authorizes.
type HostAccessStateContextKey struct{}

// HostAccessState is the host's decision on one request.
type HostAccessState struct {
	Controller HostAccessController
	Request    HostAccessRequest
	decision   HostAccessDecision
	Authorized bool
}

// RequireHostAccessLease rechecks the host's decision for a request that stays
// open. It refuses the request when the host gave no way to recheck.
func RequireHostAccessLease(ctx context.Context) error {
	if state, ok := ctx.Value(HostAccessStateContextKey{}).(*HostAccessState); ok {
		if !state.Authorized || state.decision.Revalidate == nil {
			return api.NewError(http.StatusServiceUnavailable, "access_lease_required",
				"long-lived access lease required", "", nil)
		}
		if err := state.decision.Revalidate(ctx); err != nil {
			if api.IsRequestCanceled(ctx, err) {
				return api.NewRequestCanceledError(ctx)
			}
			return api.NewError(http.StatusNotFound, "not_found", "resource not found", "", nil)
		}
		return nil
	}
	return nil
}

func revalidateHostAccess(ctx context.Context) error {
	if state, ok := ctx.Value(HostAccessStateContextKey{}).(*HostAccessState); ok {
		if !state.Authorized || state.decision.Revalidate == nil {
			return nil
		}
		return state.decision.Revalidate(ctx)
	}
	return nil
}

func withHostAccess(humaAPI huma.API, controller HostAccessController) {
	if controller == nil {
		return
	}
	humaAPI.UseMiddleware(func(ctx huma.Context, next func(huma.Context)) {
		if state, ok := ctx.Context().Value(HostAccessStateContextKey{}).(*HostAccessState); ok {
			if !state.Authorized {
				writeHostAccessError(ctx, http.StatusServiceUnavailable,
					"access_unavailable", "access decision unavailable")
				return
			}
			next(withHostAccessState(ctx, state))
			return
		}
		operation := ctx.Operation()
		if operation == nil || strings.TrimSpace(operation.OperationID) == "" {
			writeHostAccessError(ctx, http.StatusServiceUnavailable,
				"access_unavailable", "access decision unavailable")
			return
		}
		rule := hostAccessRuleFor(operation.OperationID)
		principal, ok := PrincipalFromContext(ctx.Context())
		if ok && !ValidHostPrincipal(principal) {
			writeHostAccessError(ctx, http.StatusUnauthorized,
				"authentication_required", "authentication required")
			return
		}
		if !ok {
			if rule.AcceptsFederationBearer && hasBearerHeader(ctx.Header(authHeader)) {
				next(ctx)
				return
			}
			writeHostAccessError(ctx, http.StatusUnauthorized,
				"authentication_required", "authentication required")
			return
		}

		pathParams := make(map[string]string)
		for _, parameter := range operation.Parameters {
			if parameter != nil && parameter.In == "path" {
				pathParams[parameter.Name] = ctx.Param(parameter.Name)
			}
		}
		request := HostAccessRequest{
			Subject: principal.Subject,
			Actor:   principal.Actor,
			Operation: HostOperation{
				ID: operation.OperationID, Method: operation.Method, Path: operation.Path,
				PathParams: pathParams,
			},
		}
		policy, ok := LookupHostOperationPolicy(operation.OperationID)
		if !ok {
			writeHostAccessError(ctx, http.StatusServiceUnavailable,
				"access_unavailable", "access decision unavailable")
			return
		}
		request.Operation.Policy = policy
		if projectID, ok := positiveProjectID(pathParams["project_id"]); ok {
			request.Operation.ProjectIDs = []int64{projectID}
		}
		if rule.RequiresAllProjects {
			request.Operation.AllProjects = true
		}
		state := &HostAccessState{Controller: controller, Request: request}
		if rule.ResolvedByHandler {
			next(withHostAccessState(ctx, state))
			return
		}
		if len(request.Operation.ProjectIDs) == 0 && !rule.NoProjectData {
			request.Operation.AllProjects = true
			state.Request.Operation.AllProjects = true
		}
		decision, err := controller.Authorize(ctx.Context(), request)
		if err != nil {
			apiErr := HostAccessError(ctx.Context(), err, "access decision unavailable")
			writeHostAccessError(ctx, apiErr.Status, apiErr.Code, apiErr.Message)
			return
		}
		state.decision = decision
		state.Authorized = true
		next(withHostAccessState(ctx, state))
	})
}

func withHostAccessState(ctx huma.Context, state *HostAccessState) huma.Context {
	ctx = huma.WithValue(ctx, HostAccessStateContextKey{}, state)
	fenced := db.WithAdditionalTransactionFence(ctx.Context(), func(fenceCtx context.Context, tx db.Transaction) error {
		if !state.Authorized {
			return runHostTransactionFence(fenceCtx, nil, tx)
		}
		return runHostTransactionFence(fenceCtx, state.decision.TransactionFence, tx)
	})
	return huma.WithContext(ctx, fenced)
}

// HostAccessGoverns reports whether a host access controller authorized this
// request, so further operations must be checked with it too.
func HostAccessGoverns(ctx context.Context) bool {
	state, ok := ctx.Value(HostAccessStateContextKey{}).(*HostAccessState)
	return ok && state != nil && state.Controller != nil
}

// AuthorizeAdditionalHostOperation asks the host to allow a second operation
// in the same request.
func AuthorizeAdditionalHostOperation(ctx context.Context, operationID string) (context.Context, error) {
	state, ok := ctx.Value(HostAccessStateContextKey{}).(*HostAccessState)
	if !ok || state == nil || !state.Authorized || state.Controller == nil {
		return ctx, ProjectAccessDenied()
	}
	policy, ok := LookupHostOperationPolicy(operationID)
	if !ok {
		return ctx, api.NewError(http.StatusServiceUnavailable,
			"access_unavailable", "access decision unavailable", "", nil)
	}
	operation := state.Request.Operation
	operation.ID = operationID
	operation.Policy = policy
	if operationID == "removeProject" {
		operation.Method = http.MethodDelete
		operation.Path = "/api/v1/projects/{project_id}"
	}
	decision, err := state.Controller.Authorize(ctx, HostAccessRequest{
		Subject:   state.Request.Subject,
		Actor:     state.Request.Actor,
		Operation: operation,
	})
	if err != nil || decision.TransactionFence == nil {
		return ctx, HostAccessError(ctx, err, "transaction access decision unavailable")
	}
	ctx = db.WithAdditionalTransactionFence(ctx, func(fenceCtx context.Context, tx db.Transaction) error {
		return runHostTransactionFence(fenceCtx, decision.TransactionFence, tx)
	})
	return ctx, nil
}

// HostAccessAllowsProjectUID probes whether the embedded host also grants read
// access to projectUID without mutating the request scope on refusal.
func HostAccessAllowsProjectUID(ctx context.Context, projectUID string) (bool, error) {
	state, ok := ctx.Value(HostAccessStateContextKey{}).(*HostAccessState)
	if !ok || projectUID == "" || slices.Contains(state.Request.Operation.ProjectUIDs, projectUID) {
		return true, nil
	}
	probe := state.Request
	probe.Operation.ProjectUIDs = append(slices.Clone(probe.Operation.ProjectUIDs), projectUID)
	if _, err := state.Controller.Authorize(ctx, probe); errors.Is(err, ErrHostAccessDenied) {
		return false, nil
	} else if err != nil {
		return false, HostAccessError(ctx, err, "access decision unavailable")
	}
	if _, err := AuthorizeHostProjectScope(ctx, nil, []string{projectUID}, false); err != nil {
		return false, err
	}
	return true, nil
}

func positiveProjectID(raw string) (int64, bool) {
	projectID, err := strconv.ParseInt(raw, 10, 64)
	return projectID, err == nil && projectID > 0
}

// IsolateHostAccess lets an optional lookup widen its project scope without
// changing the request's authorization, even when the host refuses it.
func IsolateHostAccess(ctx context.Context) context.Context {
	if state, ok := ctx.Value(HostAccessStateContextKey{}).(*HostAccessState); ok {
		isolated := *state
		isolated.Request.Operation.ProjectIDs = slices.Clone(state.Request.Operation.ProjectIDs)
		isolated.Request.Operation.ProjectUIDs = slices.Clone(state.Request.Operation.ProjectUIDs)
		return context.WithValue(ctx, HostAccessStateContextKey{}, &isolated)
	}
	return ctx
}

// AccessControlled reports whether project policy or a host access controller
// limits this request. AuthorizeHostProjectScope does nothing without one.
func AccessControlled(ctx context.Context) bool {
	decision, _ := ctx.Value(ProjectAccessContextKey{}).(*ProjectAccessDecision)
	_, hosted := ctx.Value(HostAccessStateContextKey{}).(*HostAccessState)
	return decision != nil || hosted
}

// AuthorizeHostProjectScope authorizes the projects a request turned out to
// touch, by project policy and by the host.
func AuthorizeHostProjectScope(
	ctx context.Context,
	projectIDs []int64,
	projectUIDs []string,
	allProjects bool,
) (context.Context, error) {
	if projectDecision, _ := ctx.Value(ProjectAccessContextKey{}).(*ProjectAccessDecision); projectDecision != nil {
		for _, id := range projectIDs {
			if id <= 0 {
				continue
			}
			project, err := projectDecision.Store.ProjectByID(ctx, id)
			if err != nil {
				if api.IsRequestCanceled(ctx, err) {
					return ctx, api.NewRequestCanceledError(ctx)
				}
				return ctx, ProjectAccessDenied()
			}
			if AuthorizeProjectTarget(ctx, project.UID) != nil {
				return ctx, ProjectAccessDenied()
			}
		}
		for _, uid := range projectUIDs {
			if err := AuthorizeProjectTarget(ctx, uid); err != nil {
				return ctx, err
			}
		}
		if allProjects {
			// A global operation may depend on any project in the actor's
			// authorized set, so revalidate that set inside its transaction.
			for _, uid := range projectDecision.ProjectUIDs {
				if err := AuthorizeProjectTarget(ctx, uid); err != nil {
					return ctx, err
				}
			}
		}
	}
	state, ok := ctx.Value(HostAccessStateContextKey{}).(*HostAccessState)
	if !ok {
		return ctx, nil
	}
	if state.Authorized && state.Request.Operation.AllProjects {
		return ctx, nil
	}
	previousProjectIDs := len(state.Request.Operation.ProjectIDs)
	previousProjectUIDs := len(state.Request.Operation.ProjectUIDs)
	previousAllProjects := state.Request.Operation.AllProjects
	state.Request.Operation.ProjectIDs = AppendUniqueInt64(
		state.Request.Operation.ProjectIDs, projectIDs...)
	state.Request.Operation.ProjectUIDs = appendUniqueString(
		state.Request.Operation.ProjectUIDs, projectUIDs...)
	state.Request.Operation.AllProjects = state.Request.Operation.AllProjects || allProjects
	scopeChanged := previousProjectIDs != len(state.Request.Operation.ProjectIDs) ||
		previousProjectUIDs != len(state.Request.Operation.ProjectUIDs) ||
		previousAllProjects != state.Request.Operation.AllProjects
	if state.Authorized && !scopeChanged {
		return ctx, nil
	}
	decision, err := state.Controller.Authorize(ctx, state.Request)
	if err != nil {
		return ctx, HostAccessError(ctx, err, "access decision unavailable")
	}
	state.decision = decision
	state.Authorized = true
	return ctx, nil
}

// AppendUniqueInt64 appends the positive IDs that values does not hold yet.
func AppendUniqueInt64(values []int64, additional ...int64) []int64 {
	for _, candidate := range additional {
		if candidate <= 0 {
			continue
		}
		found := slices.Contains(values, candidate)
		if !found {
			values = append(values, candidate)
		}
	}
	return values
}

func appendUniqueString(values []string, additional ...string) []string {
	for _, candidate := range additional {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		found := slices.Contains(values, candidate)
		if !found {
			values = append(values, candidate)
		}
	}
	return values
}

// AuthorizeHostHTTP authorizes operation for a raw HTTP handler. It writes the
// error response and returns false when the host refuses.
func AuthorizeHostHTTP(
	w http.ResponseWriter,
	r *http.Request,
	controller HostAccessController,
	operation HostOperation,
) bool {
	if controller == nil {
		return true
	}
	principal, ok := PrincipalFromContext(r.Context())
	if !ok || !ValidHostPrincipal(principal) {
		api.WriteEnvelope(w, http.StatusUnauthorized,
			"authentication_required", "authentication required")
		return false
	}
	policy, ok := LookupHostOperationPolicy(operation.ID)
	if !ok {
		api.WriteEnvelope(w, http.StatusServiceUnavailable,
			"access_unavailable", "access decision unavailable")
		return false
	}
	operation.Policy = policy
	_, err := controller.Authorize(r.Context(), HostAccessRequest{
		Subject: principal.Subject, Actor: principal.Actor, Operation: operation,
	})
	if err != nil {
		apiErr := HostAccessError(r.Context(), err, "access decision unavailable")
		api.WriteEnvelope(w, apiErr.Status, apiErr.Code, apiErr.Message)
		return false
	}
	return true
}

// HostAccessError maps a host access failure to an API error.
func HostAccessError(ctx context.Context, err error, unavailableMessage string) *api.APIError {
	if errors.Is(err, ErrHostAccessDenied) {
		return api.NewError(http.StatusNotFound, "not_found", "resource not found", "", nil)
	}
	if api.IsRequestCanceled(ctx, err) {
		return api.NewRequestCanceledError(ctx)
	}
	return api.NewError(http.StatusServiceUnavailable, "access_unavailable", unavailableMessage, "", nil)
}

func runHostTransactionFence(ctx context.Context, fence db.TransactionFence, tx db.Transaction) error {
	if fence == nil {
		return HostAccessError(ctx, nil, "transaction access decision unavailable")
	}
	err := fence(ctx, tx)
	if err == nil || api.IsRequestCanceled(ctx, err) {
		return err
	}
	return errors.Join(HostAccessError(ctx, err, "transaction access decision unavailable"), err)
}

func writeHostAccessError(ctx huma.Context, status int, code, message string) {
	body, _ := json.Marshal(api.ErrorEnvelope{
		Status: status,
		Error:  api.ErrorBody{Code: code, Message: message},
	})
	ctx.SetHeader("Content-Type", "application/json")
	ctx.SetStatus(status)
	_, _ = ctx.BodyWriter().Write(body)
}

// InternalAPIError maps an error that a handler did not expect to the API
// error the client sees.
func InternalAPIError(err error) error {
	if errors.Is(err, db.ErrTransactionFinalizationFailed) {
		return api.NewError(http.StatusServiceUnavailable, "access_unavailable",
			"transaction finalization is unavailable", "", nil)
	}
	if apiErr, ok := errors.AsType[*api.APIError](err); ok {
		return apiErr
	}
	if pending, ok := errors.AsType[*db.IssuePublicationPendingError](err); ok {
		return IssuePublicationPendingError(pending)
	}
	if apiErr := ExternalRootConflictError(err); apiErr != nil {
		return apiErr
	}
	if private, ok := errors.AsType[*db.PrivateIssuesError](err); ok {
		return api.NewError(http.StatusConflict, "private_issues", private.Error(), private.Hint(), nil)
	}
	if apiErr := RootSigningKeyAPIError(err); apiErr != nil {
		return apiErr
	}
	if errors.Is(err, ErrHostAccessDenied) {
		return FederationCredentialDenied()
	}
	if errors.Is(err, ErrHostFederationAccessUnavailable) {
		return api.NewError(http.StatusServiceUnavailable, "access_unavailable",
			"federation credential authorization is unavailable", "", nil)
	}
	return api.NewInternalError(err)
}

// RootSigningKeyAPIError keeps the project and recovery command when a write
// needs a root receipt this daemon cannot sign. It returns nil otherwise.
func RootSigningKeyAPIError(err error) error {
	keyErr, ok := errors.AsType[*db.RootSigningKeyError](err)
	if !ok {
		return nil
	}
	return api.NewError(http.StatusConflict, "root_signing_key_unavailable", keyErr.Error(),
		"kata federation root-key repin --project id:"+strconv.FormatInt(keyErr.ProjectID, 10), nil)
}

// ExternalRootConflictError maps a conflict with an issue's external root to
// an API error, or returns nil for any other error.
func ExternalRootConflictError(err error) error {
	switch {
	case errors.Is(err, db.ErrExternalRootContentOwned):
		return api.NewError(http.StatusConflict, "external_root_content_owned",
			"external root owns issue title and body",
			"unbind the external root before changing owned content", nil)
	case errors.Is(err, db.ErrExternalCommentContentOwned):
		return api.NewError(http.StatusConflict, "external_comment_content_owned",
			"external root owns comment body",
			"unbind the external root before changing owned comment content", nil)
	case errors.Is(err, db.ErrExternalRootClaimActive):
		return api.NewError(http.StatusConflict, "external_root_claim_active",
			"external root reconciliation is active",
			"retry after the external root claim is released", nil)
	case errors.Is(err, db.ErrExternalRootClaimLost):
		return api.NewError(http.StatusConflict, "external_root_claim_lost",
			"external root claim is no longer held",
			"claim the external root again before retrying", nil)
	case errors.Is(err, db.ErrExternalRootIssueSyncConflict):
		return api.NewError(http.StatusConflict, "external_root_issue_sync_conflict",
			"issue sync conflicts with external root ownership",
			"remove the conflicting issue sync or external root binding", nil)
	default:
		return nil
	}
}
