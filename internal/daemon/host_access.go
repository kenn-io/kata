package daemon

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

type hostAccessStateContextKey struct{}

type hostAccessState struct {
	controller HostAccessController
	request    HostAccessRequest
	decision   HostAccessDecision
	authorized bool
}

func requireHostAccessLease(ctx context.Context) error {
	if state, ok := ctx.Value(hostAccessStateContextKey{}).(*hostAccessState); ok {
		if !state.authorized || state.decision.Revalidate == nil {
			return api.NewError(http.StatusServiceUnavailable, "access_lease_required",
				"long-lived access lease required", "", nil)
		}
		if err := state.decision.Revalidate(ctx); err != nil {
			return api.NewError(http.StatusNotFound, "not_found", "resource not found", "", nil)
		}
		return nil
	}
	return nil
}

func revalidateHostAccess(ctx context.Context) error {
	if state, ok := ctx.Value(hostAccessStateContextKey{}).(*hostAccessState); ok {
		if !state.authorized || state.decision.Revalidate == nil {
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
		if state, ok := ctx.Context().Value(hostAccessStateContextKey{}).(*hostAccessState); ok {
			if !state.authorized {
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
		if ok && !validHostPrincipal(principal) {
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
		policy, ok := hostOperationPolicy(operation.OperationID)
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
		state := &hostAccessState{controller: controller, request: request}
		if rule.ResolvedByHandler {
			next(withHostAccessState(ctx, state))
			return
		}
		if len(request.Operation.ProjectIDs) == 0 && !rule.NoProjectData {
			request.Operation.AllProjects = true
			state.request.Operation.AllProjects = true
		}
		decision, err := controller.Authorize(ctx.Context(), request)
		if errors.Is(err, ErrHostAccessDenied) {
			writeHostAccessError(ctx, http.StatusNotFound, "not_found", "resource not found")
			return
		}
		if err != nil {
			writeHostAccessError(ctx, http.StatusServiceUnavailable,
				"access_unavailable", "access decision unavailable")
			return
		}
		state.decision = decision
		state.authorized = true
		next(withHostAccessState(ctx, state))
	})
}

func withHostAccessState(ctx huma.Context, state *hostAccessState) huma.Context {
	ctx = huma.WithValue(ctx, hostAccessStateContextKey{}, state)
	fenced := db.WithAdditionalTransactionFence(ctx.Context(), func(
		fenceCtx context.Context,
		transaction db.Transaction,
	) error {
		if !state.authorized || state.decision.TransactionFence == nil {
			return api.NewError(http.StatusServiceUnavailable,
				"access_unavailable", "transaction access decision unavailable", "", nil)
		}
		if err := state.decision.TransactionFence(fenceCtx, transaction); err != nil {
			if errors.Is(err, ErrHostAccessDenied) {
				return errors.Join(api.NewError(http.StatusNotFound, "not_found", "resource not found", "", nil), err)
			}
			return errors.Join(api.NewError(http.StatusServiceUnavailable,
				"access_unavailable", "transaction access decision unavailable", "", nil), err)
		}
		return nil
	})
	return huma.WithContext(ctx, fenced)
}

// hostAccessGoverns reports whether a host access controller authorized this
// request, so further operations must be checked with it too.
func hostAccessGoverns(ctx context.Context) bool {
	state, ok := ctx.Value(hostAccessStateContextKey{}).(*hostAccessState)
	return ok && state != nil && state.controller != nil
}

// hostAllowsFederationStatus checks the project-scoped federation read grant
// before returning workspace federation data.
func hostAllowsFederationStatus(ctx context.Context, projectID int64, projectUID string) error {
	if !hostAccessGoverns(ctx) {
		return nil
	}
	state := ctx.Value(hostAccessStateContextKey{}).(*hostAccessState)
	policy, ok := hostOperationPolicy("getProjectFederationStatus")
	if !ok || !state.authorized {
		return projectAccessDenied()
	}
	request := state.request
	request.Operation = HostOperation{
		ID: "getProjectFederationStatus", Method: http.MethodGet, Path: "/api/v1/projects/{project_id}/federation/status",
		PathParams: map[string]string{"project_id": strconv.FormatInt(projectID, 10)},
		ProjectIDs: []int64{projectID}, ProjectUIDs: []string{projectUID}, Policy: policy,
	}
	_, err := state.controller.Authorize(ctx, request)
	return hostProjectAccessError(err)
}

func hostProjectAccessError(err error) error {
	if errors.Is(err, ErrHostAccessDenied) {
		return projectAccessDenied()
	}
	if err != nil {
		return api.NewError(http.StatusServiceUnavailable,
			"access_unavailable", "access decision unavailable", "", nil)
	}
	return nil
}

func authorizeAdditionalHostOperation(ctx context.Context, operationID string) (context.Context, error) {
	state, ok := ctx.Value(hostAccessStateContextKey{}).(*hostAccessState)
	if !ok || state == nil || !state.authorized || state.controller == nil {
		return ctx, projectAccessDenied()
	}
	policy, ok := hostOperationPolicy(operationID)
	if !ok {
		return ctx, api.NewError(http.StatusServiceUnavailable,
			"access_unavailable", "access decision unavailable", "", nil)
	}
	operation := state.request.Operation
	operation.ID = operationID
	operation.Policy = policy
	if operationID == "removeProject" {
		operation.Method = http.MethodDelete
		operation.Path = "/api/v1/projects/{project_id}"
	}
	decision, err := state.controller.Authorize(ctx, HostAccessRequest{
		Subject:   state.request.Subject,
		Actor:     state.request.Actor,
		Operation: operation,
	})
	if errors.Is(err, ErrHostAccessDenied) {
		return ctx, projectAccessDenied()
	}
	if err != nil || decision.TransactionFence == nil {
		return ctx, api.NewError(http.StatusServiceUnavailable,
			"access_unavailable", "transaction access decision unavailable", "", nil)
	}
	ctx = db.WithAdditionalTransactionFence(ctx, func(
		fenceCtx context.Context,
		transaction db.Transaction,
	) error {
		if err := decision.TransactionFence(fenceCtx, transaction); err != nil {
			if errors.Is(err, ErrHostAccessDenied) {
				return errors.Join(api.NewError(http.StatusNotFound, "not_found", "resource not found", "", nil), err)
			}
			return errors.Join(api.NewError(http.StatusServiceUnavailable,
				"access_unavailable", "transaction access decision unavailable", "", nil), err)
		}
		return nil
	})
	return ctx, nil
}

// hostAccessAllowsProjectUID probes whether the embedded host also grants read
// access to projectUID without mutating the request scope on refusal.
func hostAccessAllowsProjectUID(ctx context.Context, projectUID string) (bool, error) {
	state, ok := ctx.Value(hostAccessStateContextKey{}).(*hostAccessState)
	if !ok || projectUID == "" || slices.Contains(state.request.Operation.ProjectUIDs, projectUID) {
		return true, nil
	}
	probe := state.request
	probe.Operation.ProjectUIDs = append(slices.Clone(probe.Operation.ProjectUIDs), projectUID)
	if _, err := state.controller.Authorize(ctx, probe); errors.Is(err, ErrHostAccessDenied) {
		return false, nil
	} else if err != nil {
		return false, api.NewError(http.StatusServiceUnavailable,
			"access_unavailable", "access decision unavailable", "", nil)
	}
	if _, err := authorizeHostProjectScope(ctx, nil, []string{projectUID}, false); err != nil {
		return false, err
	}
	return true, nil
}

func positiveProjectID(raw string) (int64, bool) {
	projectID, err := strconv.ParseInt(raw, 10, 64)
	return projectID, err == nil && projectID > 0
}

func authorizeHostProjectScope(
	ctx context.Context,
	projectIDs []int64,
	projectUIDs []string,
	allProjects bool,
) (context.Context, error) {
	if projectDecision, _ := ctx.Value(projectAccessContextKey{}).(*ProjectAccessDecision); projectDecision != nil {
		for _, id := range projectIDs {
			if id <= 0 {
				continue
			}
			project, err := projectDecision.store.ProjectByID(ctx, id)
			if err != nil || authorizeProjectTarget(ctx, project.UID) != nil {
				return ctx, projectAccessDenied()
			}
		}
		for _, uid := range projectUIDs {
			if err := authorizeProjectTarget(ctx, uid); err != nil {
				return ctx, err
			}
		}
		if allProjects {
			// A global operation may depend on any project in the actor's
			// authorized set, so revalidate that set inside its transaction.
			for _, uid := range projectDecision.ProjectUIDs {
				if err := authorizeProjectTarget(ctx, uid); err != nil {
					return ctx, err
				}
			}
		}
	}
	state, ok := ctx.Value(hostAccessStateContextKey{}).(*hostAccessState)
	if !ok {
		return ctx, nil
	}
	if state.authorized && state.request.Operation.AllProjects {
		return ctx, nil
	}
	previousProjectIDs := len(state.request.Operation.ProjectIDs)
	previousProjectUIDs := len(state.request.Operation.ProjectUIDs)
	previousAllProjects := state.request.Operation.AllProjects
	state.request.Operation.ProjectIDs = appendUniqueInt64(
		state.request.Operation.ProjectIDs, projectIDs...)
	state.request.Operation.ProjectUIDs = appendUniqueString(
		state.request.Operation.ProjectUIDs, projectUIDs...)
	state.request.Operation.AllProjects = state.request.Operation.AllProjects || allProjects
	scopeChanged := previousProjectIDs != len(state.request.Operation.ProjectIDs) ||
		previousProjectUIDs != len(state.request.Operation.ProjectUIDs) ||
		previousAllProjects != state.request.Operation.AllProjects
	if state.authorized && !scopeChanged {
		return ctx, nil
	}
	decision, err := state.controller.Authorize(ctx, state.request)
	if err := hostProjectAccessError(err); err != nil {
		return ctx, err
	}
	state.decision = decision
	state.authorized = true
	return ctx, nil
}

func appendUniqueInt64(values []int64, additional ...int64) []int64 {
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

func authorizeHostHTTP(
	w http.ResponseWriter,
	r *http.Request,
	controller HostAccessController,
	operation HostOperation,
) bool {
	if controller == nil {
		return true
	}
	principal, ok := PrincipalFromContext(r.Context())
	if !ok || !validHostPrincipal(principal) {
		api.WriteEnvelope(w, http.StatusUnauthorized,
			"authentication_required", "authentication required")
		return false
	}
	policy, ok := hostOperationPolicy(operation.ID)
	if !ok {
		api.WriteEnvelope(w, http.StatusServiceUnavailable,
			"access_unavailable", "access decision unavailable")
		return false
	}
	operation.Policy = policy
	_, err := controller.Authorize(r.Context(), HostAccessRequest{
		Subject: principal.Subject, Actor: principal.Actor, Operation: operation,
	})
	if errors.Is(err, ErrHostAccessDenied) {
		api.WriteEnvelope(w, http.StatusNotFound, "not_found", "resource not found")
		return false
	}
	if err != nil {
		api.WriteEnvelope(w, http.StatusServiceUnavailable,
			"access_unavailable", "access decision unavailable")
		return false
	}
	return true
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

func internalAPIError(err error) error {
	if errors.Is(err, db.ErrTransactionFinalizationFailed) {
		return api.NewError(http.StatusServiceUnavailable, "access_unavailable",
			"transaction finalization is unavailable", "", nil)
	}
	if apiErr, ok := errors.AsType[*api.APIError](err); ok {
		return apiErr
	}
	if pending, ok := errors.AsType[*db.IssuePublicationPendingError](err); ok {
		return issuePublicationPendingError(pending)
	}
	if apiErr := externalRootConflictError(err); apiErr != nil {
		return apiErr
	}
	if apiErr := rootSigningKeyAPIError(err); apiErr != nil {
		return apiErr
	}
	if errors.Is(err, ErrHostAccessDenied) {
		return federationCredentialDenied()
	}
	if errors.Is(err, errHostFederationAccessUnavailable) {
		return api.NewError(http.StatusServiceUnavailable, "access_unavailable",
			"federation credential authorization is unavailable", "", nil)
	}
	return api.NewError(http.StatusInternalServerError, "internal", err.Error(), "", nil)
}

// rootSigningKeyAPIError keeps the project and recovery command when a write
// needs a root receipt this daemon cannot sign. It returns nil otherwise.
func rootSigningKeyAPIError(err error) error {
	keyErr, ok := errors.AsType[*db.RootSigningKeyError](err)
	if !ok {
		return nil
	}
	return api.NewError(http.StatusConflict, "root_signing_key_unavailable", keyErr.Error(),
		"kata federation root-key repin --project "+keyErr.Project, nil)
}

func externalRootConflictError(err error) error {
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
