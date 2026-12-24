package replica

import (
	"errors"
	"net/http"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

var errFederationReplicaSigningRequired = errors.New("hub requires signed federation requests")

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

func federationAdoptionAPIError(err error) *api.APIError {
	if errors.Is(err, db.ErrAdoptionPendingStatus) {
		return api.NewError(http.StatusConflict, "federation_lifecycle_blocked", "a status change is queued", "enable sync, wait for delivery, disable sync, and join again", nil)
	}
	if errors.Is(err, db.ErrFederationProjectIdentityRequired) {
		return api.NewError(http.StatusConflict, "federation_project_identity_required", db.ErrFederationProjectIdentityRequired.Error(),
			"leave the joined projects still replaying this history before adopting this former project under a different UID", nil)
	}
	return nil
}

// FederationReplicaAPIError maps a failure to join, leave, or rebind a replica
// to an API error.
func FederationReplicaAPIError(err error) error {
	if busy := httpd.ForwardedHubBusy(err); busy != nil {
		return busy
	}
	if apiErr := RelayCrossProjectLinksAPIError(err); apiErr != nil {
		return apiErr
	}
	if apiErr := federationAdoptionAPIError(err); apiErr != nil {
		return apiErr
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
		return FederationFeatureError(err)
	}
	var serviceErr *FederationReplicaError
	if !errors.As(err, &serviceErr) {
		return httpd.InternalAPIError(err)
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
		return httpd.InternalAPIError(err)
	}
}

// FederationError maps a federation storage failure to an API error.
func FederationError(err error) error {
	if errors.Is(err, db.ErrNotFound) {
		return api.NewError(404, "federation_not_found", "federation metadata not found", "", nil)
	}
	if errors.Is(err, db.ErrIssueSyncFederationBinding) {
		return httpd.IssueSyncFederationConflict()
	}
	if errors.Is(err, db.ErrFederationNotEnabled) {
		return api.NewError(http.StatusConflict, "federation_not_enabled", err.Error(), "", nil)
	}
	return httpd.InternalAPIError(err)
}

// FederationFeatureError maps a federation failure to an API error, with
// advice for hub restores and peers that need an upgrade.
func FederationFeatureError(err error) error {
	if errors.Is(err, db.ErrFederationCursorAhead) {
		return api.NewError(http.StatusConflict, "federation_cursor_ahead", err.Error(), "If the administrator restored a backup, run `kata federation leave <project>` on this computer. Get a fresh `kata federation join` command from the hub administrator and run it without `--adopt-existing`. Changes the backup lost stay on this computer and aren't sent back. If the administrator is rebuilding the hub's local project copy, wait for its next successful sync, then retry. Ask the administrator which operation ran if you're unsure. Restore guide: https://katatracker.com/docs/operations/backup-restore/", nil)
	}
	if errors.Is(err, db.ErrUnsupportedEventFeatures) {
		return api.NewError(http.StatusConflict, "unsupported_event_features", err.Error(), "Upgrade the peer to support the required event features listed in this error", nil)
	}
	return FederationError(err)
}

// RelayCrossProjectLinksAPIError intentionally omits endpoints: a project
// member may not be allowed to see the other project involved in a link.
func RelayCrossProjectLinksAPIError(err error) *api.APIError {
	if !errors.Is(err, db.ErrFederationCrossProjectBoundary) {
		return nil
	}
	return api.NewRelayCrossProjectLinksError("local")
}
