package httpd

import (
	"errors"
	"net/http"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

const owningHubHint = "Run the same command against the project's owning hub, for example with --daemon <hub-name>."

// FederationReadOnlyError maps a write that a federated replica refuses to its
// API error, or returns nil for any other error.
func FederationReadOnlyError(err error) error {
	if errors.Is(err, db.ErrPrivateIssueSharedElsewhere) {
		return api.NewError(409, "private_issue_shared_elsewhere", db.ErrPrivateIssueSharedElsewhere.Error(), "", nil)
	}
	if errors.Is(err, db.ErrPrivateIssueGoneFromHub) {
		return api.NewError(409, "private_issue_gone_from_hub", db.ErrPrivateIssueGoneFromHub.Error(), "", nil)
	}
	if errors.Is(err, db.ErrFederatedMoveUnsharedHistory) {
		return api.NewError(409, "federated_move_unsupported", db.ErrFederatedMoveUnsharedHistory.Error(),
			"Move the task on the project's owning hub instead, for example with --daemon <hub-name>.", nil)
	}
	if errors.Is(err, db.ErrFederatedMoveUnsupported) {
		return api.NewError(409, "federated_move_unsupported",
			"cross-project moves involving a federated project are unsupported unless both projects use the same active hub",
			"create the issue in the target project and link it to the original issue", nil)
	}
	if errors.Is(err, db.ErrFederatedReadOnly) {
		if mismatch, ok := errors.AsType[*db.LinkServerMismatchError](err); ok {
			return api.NewError(409, "link_server_mismatch", mismatch.Error(), "",
				map[string]any{"spoke_project": mismatch.From, "other_project": mismatch.To})
		}
		if errors.Is(err, db.ErrFederationCrossProjectBoundary) {
			return api.NewError(409, "relay_link_unsupported", db.ErrFederationCrossProjectBoundary.Error(), "", nil)
		}
		if errors.Is(err, db.ErrRecurringHubRequired) {
			return api.NewError(409, "federated_read_only", db.ErrRecurringHubRequired.Error(),
				owningHubHint, nil)
		}
		return api.NewError(409, "federated_read_only", err.Error(), "", nil)
	}
	return nil
}

// RejectRelayCredentialOnLegacyEvents refuses a relay credential on the direct
// event endpoints.
func RejectRelayCredentialOnLegacyEvents(principal FederationPrincipal) error {
	if principal.RelayBindingUID == "" {
		return nil
	}
	return api.NewError(http.StatusForbidden, "relay_protocol_required",
		"negotiated relay credentials must use the relay transport endpoints", "", nil)
}

// IssueSyncFederationConflict reports a 409 for the lifecycle rule that an
// issue-synced project cannot become a federation spoke.
func IssueSyncFederationConflict() error {
	return api.NewError(409, "issue_sync_federation_conflict",
		"project has issue sync enabled; run GitHub sync on the federation hub, or disable issue sync before joining this project as a spoke", "", nil)
}

// FederationBridgeHubRejection maps a hub's refusal to an API error. It is an
// upstream failure: the local daemon accepted the caller,
// then the hub refused what the daemon sent. Returning the hub's own 3xx or
// 4xx would make a hub 401, 403 or 404 look like a local authorization or
// lookup failure, so those become 502 with the hub status in data. A hub 5xx
// stays a retryable server status. The known relay link conflict is handled
// separately with a safe public message and remains a 409.
func FederationBridgeHubRejection(status int) *api.APIError {
	data := map[string]any{"hub_status": status}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusPreconditionRequired:
		return api.NewError(http.StatusBadGateway, "hub_credential_rejected", "selected hub rejected the presented credential", "check the hub account, its project access and the hub's signing policy", data)
	case status < 500:
		status = http.StatusBadGateway
	}
	return api.NewError(status, "hub_request_rejected", "selected hub rejected the request", "check account access and selected project", data)
}
