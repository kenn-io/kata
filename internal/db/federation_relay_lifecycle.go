package db

import (
	"context"
)

// RelayLifecycleStore exposes the same native preflight used at destructive
// commit. Call before external credential teardown; normal pause retains intent.
type RelayLifecycleStore interface {
	ValidateRelayLifecycle(context.Context, int64) error
	ValidateFederationLeave(context.Context, int64) error
}

// RelayDisconnectFenceStore validates retained relay work and disables relay
// writes in the same native transaction before upstream revocation.
type RelayDisconnectFenceStore interface {
	FenceRelayDisconnect(context.Context, int64) error
	FenceFederationLeave(context.Context, int64) error
}

// EndedFederationLeaveFenceStore fences a leave after the provider confirms access ended.
type EndedFederationLeaveFenceStore interface {
	FenceEndedFederationLeave(context.Context, int64) error
}

// RelayLocalDetacher detaches a relay replica without its upstream hub. It
// discards the binding's undeliverable outbox, inbox and cursor state, keeps
// the project and its issues, and refuses while downstream enrollments remain
// active with ErrFederationResetBlockedByDownstream.
type RelayLocalDetacher interface {
	DetachRelayReplicaLocally(context.Context, int64) (LeaveFederationResult, error)
}

// FederationRejoinResetter clears a federated project's local history,
// projection, binding, provenance, and relay metadata so it can rejoin a
// restored server cleanly while keeping the project row and its aliases. It
// refuses while active downstream enrollments remain with
// ErrFederationResetBlockedByDownstream.
type FederationRejoinResetter interface {
	ResetProjectForRejoin(context.Context, int64) error
}
