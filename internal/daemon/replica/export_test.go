package replica

import (
	"strings"

	"go.kenn.io/kata/internal/db"
)

// ForgetFederationReplicaTransitionsForTest drops every in-memory leave state
// held for store's daemon, as a daemon restart does. Durable credential markers
// are untouched.
func ForgetFederationReplicaTransitionsForTest(store db.Storage) {
	prefix := store.InstanceUID() + "\x00"
	FederationReplicaTransitions.mu.Lock()
	defer FederationReplicaTransitions.mu.Unlock()
	for key := range FederationReplicaTransitions.transitions {
		if strings.HasPrefix(key, prefix) {
			delete(FederationReplicaTransitions.transitions, key)
		}
	}
}

// FederationReplicaLeavePreparedForTest reports whether any leave preparation
// for projectName is outstanding.
func FederationReplicaLeavePreparedForTest(store db.Storage, projectName string) bool {
	FederationReplicaTransitions.mu.RLock()
	defer FederationReplicaTransitions.mu.RUnlock()
	transition, ok := FederationReplicaTransitions.transitions[FederationReplicaTransitionKey(store, projectName)]
	return ok && len(transition.preparations) > 0
}
