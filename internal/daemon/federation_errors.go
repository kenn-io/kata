package daemon

import (
	"errors"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

const owningHubHint = "Run the same command against the project's owning hub, for example with --daemon <hub-name>."

func federationReadOnlyError(err error) error {
	if errors.Is(err, db.ErrFederatedMoveUnsharedHistory) {
		return api.NewError(409, "federated_move_unsupported", db.ErrFederatedMoveUnsharedHistory.Error(), "", nil)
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
