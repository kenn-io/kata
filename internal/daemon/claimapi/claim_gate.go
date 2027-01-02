package claimapi

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

// Leave the local lease check and mutation time inside the CLI request budget.
// Explicit lease actions retain the hub client's longer timeout.
const mutationClaimStatusRefreshTimeout = 500 * time.Millisecond

// RequireFederatedIssueClaim refuses a write to a federated issue unless actor
// holds its claim. It asks the hub for the current claim first.
func RequireFederatedIssueClaim(
	ctx context.Context,
	cfg httpd.Config,
	_ int64,
	issue db.Issue,
	actor string,
) error {
	return RequireFederatedIssueClaimWithRefresh(ctx, cfg, issue, actor, true)
}

// RequireFederatedIssueClaimWithRefresh is RequireFederatedIssueClaim, and asks
// the hub only when refresh is set. Move previews check cached authority without remote refresh or cache writes.
func RequireFederatedIssueClaimWithRefresh(
	ctx context.Context,
	cfg httpd.Config,
	issue db.Issue,
	actor string,
	refresh bool,
) error {
	return RequireFederatedIssueClaimWithResult(ctx, cfg, issue, actor, refresh, nil)
}

// ClaimRefreshResult describes the binding that a claim check used. Known is
// set when the hub answered; Missing is set when the hub has no such issue.
type ClaimRefreshResult struct {
	Binding db.FederationBinding
	Known   bool
	Missing bool
}

// RequireFederatedIssueClaimWithResult is
// RequireFederatedIssueClaimWithRefresh, and fills result with what the
// refresh found.
func RequireFederatedIssueClaimWithResult(ctx context.Context, cfg httpd.Config, issue db.Issue, actor string, refresh bool, result *ClaimRefreshResult) error {
	principal := db.ClaimPrincipal{
		HolderInstanceUID: cfg.DB.InstanceUID(),
		Holder:            strings.TrimSpace(actor),
	}
	if cfg.HostAccess != nil {
		requestPrincipal, ok := httpd.PrincipalFromContext(ctx)
		if !ok || !httpd.ValidHostPrincipal(requestPrincipal) {
			return api.NewError(http.StatusUnauthorized, "auth_required",
				"valid host principal required", "", nil)
		}
		principal = httpd.HostClaimPrincipal(cfg, api.ClaimActionBody{}, requestPrincipal.Subject).ClaimPrincipal
	}
	return CheckFederatedIssueClaim(ctx, cfg, issue, principal, refresh, false, result)
}

// RequireFederatedIssueClaimForPrincipal is RequireFederatedIssueClaim for a
// caller whose claim identity is already known.
func RequireFederatedIssueClaimForPrincipal(
	ctx context.Context,
	cfg httpd.Config,
	_ int64,
	issue db.Issue,
	principal db.ClaimPrincipal,
) error {
	return requireFederatedIssueClaimForPrincipalWithRefresh(ctx, cfg, issue, principal, true)
}

func requireFederatedIssueClaimForPrincipalWithRefresh(
	ctx context.Context,
	cfg httpd.Config,
	issue db.Issue,
	principal db.ClaimPrincipal,
	refresh bool,
) error {
	return CheckFederatedIssueClaim(ctx, cfg, issue, principal, refresh, false, nil)
}

// CheckFederatedIssueClaim refuses a write unless principal holds the claim.
// Service calls must admit external I/O through a transaction fence and retain
// every component of the authenticated forwarded lease identity.
func CheckFederatedIssueClaim(ctx context.Context, cfg httpd.Config, issue db.Issue, principal db.ClaimPrincipal, refresh, service bool, result *ClaimRefreshResult) error {
	// Claims belong to the resolved issue in its current project.
	projectID := issue.ProjectID

	finishTransport, err := BeginClaimFederationTransport(ctx, cfg, projectID)
	if err != nil {
		return err
	}
	defer finishTransport()

	binding, err := cfg.DB.FederationBindingByProject(ctx, projectID)
	if errors.Is(err, db.ErrNotFound) {
		if service {
			return httpd.AttachmentError(503, "federation_offline")
		}
		return nil
	}
	if err != nil {
		return httpd.InternalAPIError(err)
	}
	if !binding.Enabled {
		if service {
			return httpd.AttachmentError(503, "federation_offline")
		}
		return nil
	}
	if binding.Role == db.FederationRoleSpoke && !binding.PushEnabled {
		return httpd.FederationReadOnlyError(db.ErrFederatedReadOnly)
	}

	// A relay caches a downstream lease in that incoming hop's identity, just
	// as its acquire response is remapped. Only local callers need the first
	// binding transform here; forwarding to the next hop transforms separately.
	if !service || binding.RelayConfig == nil || principal.HolderInstanceUID == cfg.DB.InstanceUID() {
		principal = boundSpokeClaimPrincipal(binding, principal, cfg.DB.InstanceUID())
	}

	if refresh && binding.Role == db.FederationRoleSpoke {
		if err := refreshSpokeClaimStatusForGate(ctx, cfg, binding, issue, result); err != nil {
			return err
		}
	}

	err = cfg.DB.CheckClaimGate(ctx, db.ClaimGateParams{
		ApplyTransactionFence: service,
		ProjectID:             projectID,
		IssueRef:              issue.UID,
		Principal:             principal,
		Now:                   time.Now().UTC(),
	})
	if err != nil {
		return claimGateAPIError(err)
	}
	return nil
}

// RequireFederatedHubIssueClaim refuses a write on a hub unless actor holds
// the issue's claim. It allows every write on a spoke.
func RequireFederatedHubIssueClaim(
	ctx context.Context,
	cfg httpd.Config,
	_ int64,
	issue db.Issue,
	actor string,
) error {
	projectID := issue.ProjectID

	binding, err := cfg.DB.FederationBindingByProject(ctx, projectID)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		return httpd.InternalAPIError(err)
	}
	if !binding.Enabled || binding.Role != db.FederationRoleHub {
		return nil
	}
	return RequireFederatedIssueClaim(ctx, cfg, projectID, issue, actor)
}

func refreshSpokeClaimStatusForGate(
	ctx context.Context,
	cfg httpd.Config,
	binding db.FederationBinding,
	issue db.Issue,
	result *ClaimRefreshResult,
) error {
	remoteCtx, cancelRemote := context.WithTimeout(ctx, mutationClaimStatusRefreshTimeout)
	defer cancelRemote()
	remote, cred, err := ClaimForwardClient(remoteCtx, cfg, binding)
	if err != nil {
		if remoteCtx.Err() != nil || isOfflineClaimRefreshError(err) {
			return nil
		}
		return err
	}
	resp, err := remote.ClaimStatus(remoteCtx, cred.HubProjectID, issue.UID)
	if err != nil {
		if isTransportClaimError(err) || isOfflineClaimHubStatusError(err) {
			return nil
		}
		pending, pendingErr := isPendingSpokePushClaimStatusMiss(ctx, cfg, binding, issue, err)
		if pendingErr != nil {
			return pendingErr
		}
		var status *ClaimHubStatusError
		missingRelayIssue := result != nil && binding.RelayConfig != nil && errors.As(err, &status) && status != nil && status.StatusCode == http.StatusNotFound && (HubStatusErrorCode(status) == "issue_not_found" || HubStatusErrorCode(status) == "hub_claim_failed")
		if pending || missingRelayIssue {
			if result != nil {
				*result = ClaimRefreshResult{Binding: binding, Known: true, Missing: true}
			}
			return nil
		}
		return ClaimForwardError(err)
	}
	if result != nil {
		*result = ClaimRefreshResult{Binding: binding, Known: true}
	}
	resp, err = remapCachedClaimStatus(ctx, cfg.DB, binding.ProjectID, issue.UID, resp)
	if err != nil {
		return StoreAPIError(err)
	}
	if err := cfg.DB.ApplyClaimStatus(ctx, binding.ProjectID, issue.UID, claimStatusFromAPI(resp)); err != nil {
		return StoreAPIError(err)
	}
	return nil
}

// RefreshCachedClaimStatus fetches the hub's current claim status for one issue
// using an already-opened forward client and caches it locally.
func RefreshCachedClaimStatus(
	ctx context.Context,
	cfg httpd.Config,
	remote *ClaimHubClient,
	hubProjectID int64,
	localProjectID int64,
	issueUID string,
) error {
	refreshCtx, cancel := context.WithTimeout(ctx, mutationClaimStatusRefreshTimeout)
	defer cancel()
	resp, err := remote.ClaimStatus(refreshCtx, hubProjectID, issueUID)
	if err != nil {
		return err
	}
	resp, err = remapCachedClaimStatus(refreshCtx, cfg.DB, localProjectID, issueUID, resp)
	if err != nil {
		return err
	}
	return cfg.DB.ApplyClaimStatus(refreshCtx, localProjectID, issueUID, claimStatusFromAPI(resp))
}

func isPendingSpokePushClaimStatusMiss(
	ctx context.Context,
	cfg httpd.Config,
	binding db.FederationBinding,
	issue db.Issue,
	err error,
) (bool, error) {
	var statusErr *ClaimHubStatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusNotFound {
		return false, nil
	}
	if HubStatusErrorCode(statusErr) != "issue_not_found" {
		return false, nil
	}
	if binding.Role != db.FederationRoleSpoke || !binding.PushEnabled {
		return false, nil
	}
	pending, err := PendingPushMayMaterializeIssue(ctx, cfg.DB, binding, issue.UID)
	if err != nil {
		return false, httpd.InternalAPIError(err)
	}
	return pending, nil
}

// HubStatusErrorCode returns the error code in a hub's response, or "" when it
// has none.
func HubStatusErrorCode(err *ClaimHubStatusError) string {
	if err == nil {
		return ""
	}
	var env api.ErrorEnvelope
	if json.Unmarshal([]byte(err.Body), &env) != nil {
		return ""
	}
	return strings.TrimSpace(env.Error.Code)
}

// PendingPushMayMaterializeIssue reports whether the hub may still learn of
// the issue from this spoke.
func PendingPushMayMaterializeIssue(
	ctx context.Context,
	store db.Storage,
	binding db.FederationBinding,
	issueUID string,
) (bool, error) {
	kept, err := store.FederationKeptIssue(ctx, binding.ProjectID, issueUID)
	if err != nil || kept {
		return kept, err
	}
	id, err := db.PendingFederationMaterializingEventID(ctx, store, binding.ProjectID, binding.PushCursorEventID, issueUID)
	return id > 0, err
}

func isOfflineClaimRefreshError(err error) bool {
	var apiErr *api.APIError
	if !errors.As(err, &apiErr) || apiErr == nil {
		return false
	}
	return apiErr.Status == http.StatusServiceUnavailable &&
		apiErr.Code == "federation_offline"
}

func isOfflineClaimHubStatusError(err error) bool {
	var statusErr *ClaimHubStatusError
	if !errors.As(err, &statusErr) || statusErr == nil || statusErr.StatusCode != http.StatusServiceUnavailable {
		return false
	}
	return HubStatusErrorCode(statusErr) == "federation_offline"
}

func claimGateAPIError(err error) error {
	switch {
	case errors.Is(err, httpd.ErrHostFederationAccessUnavailable), errors.Is(err, db.ErrTransactionFinalizationFailed):
		return api.NewError(http.StatusServiceUnavailable, "access_unavailable", "federation access decision unavailable", "", nil)
	case errors.Is(err, httpd.ErrHostAccessDenied):
		return httpd.FederationCredentialDenied()
	case errors.Is(err, db.ErrClaimDenied):
		return api.NewError(http.StatusConflict, "claim_denied",
			"lease denied for federated issue mutation", "run kata federation lease acquire <ref>", nil)
	case errors.Is(err, db.ErrClaimExpired):
		return api.NewError(http.StatusConflict, "claim_expired",
			"lease expired for federated issue mutation", "run kata federation lease acquire <ref>", nil)
	case errors.Is(err, db.ErrClaimRequired), errors.Is(err, db.ErrPendingClaimNotAuthoritative):
		return api.NewError(http.StatusConflict, "claim_required",
			"lease is not authoritative for this federated issue mutation", "run kata show <ref>", nil)
	case errors.Is(err, db.ErrClaimValidation):
		return api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
	case errors.Is(err, db.ErrNotFound):
		return api.NewError(http.StatusNotFound, "issue_not_found", "issue not found", "", nil)
	default:
		return httpd.InternalAPIError(err)
	}
}

// SameDocbankForwardRoute reports whether two bindings forward attachments the
// same way.
func SameDocbankForwardRoute(a, b db.FederationBinding) bool {
	if a.Role != b.Role || a.Enabled != b.Enabled || a.PushEnabled != b.PushEnabled || a.HubURL != b.HubURL || a.HubProjectID != b.HubProjectID || a.HubProjectUID != b.HubProjectUID || a.AllowInsecure != b.AllowInsecure {
		return false
	}
	if a.RelayConfig == nil {
		return b.RelayConfig == nil
	}
	return b.RelayConfig != nil && a.RelayConfig.BindingUID == b.RelayConfig.BindingUID && a.RelayConfig.AuthorityUID == b.RelayConfig.AuthorityUID
}
