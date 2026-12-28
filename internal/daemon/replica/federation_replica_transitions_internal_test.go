package replica

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestFederationReplicaRegistry() *federationReplicaRegistry {
	return &federationReplicaRegistry{
		transitions: make(map[string]*federationReplicaTransition),
	}
}

// testPreparation names a leave preparation of project 1.
func testPreparation(id string) FederationReplicaPreparation {
	return FederationReplicaPreparation{projectID: 1, id: id}
}

func TestFederationReplicaRegistryStateTransitions(t *testing.T) {
	for _, tc := range []struct {
		name  string
		apply func(r *federationReplicaRegistry, key string)
		want  federationReplicaTransitionState
	}{
		{
			name:  "unseen key is idle",
			apply: func(*federationReplicaRegistry, string) {},
			want:  FederationReplicaIdle,
		},
		{
			name: "prepared leave is leave-pending",
			apply: func(r *federationReplicaRegistry, key string) {
				r.MarkLeavePending(key, testPreparation("first"))
			},
			want: FederationReplicaLeavePending,
		},
		{
			name: "completed leave is left",
			apply: func(r *federationReplicaRegistry, key string) {
				r.MarkLeavePending(key, testPreparation("first"))
				r.MarkLeft(key)
			},
			want: FederationReplicaLeft,
		},
		{
			name: "leave completed without preparation is left",
			apply: func(r *federationReplicaRegistry, key string) {
				r.MarkLeft(key)
			},
			want: FederationReplicaLeft,
		},
		{
			name: "rolled back preparation is idle again",
			apply: func(r *federationReplicaRegistry, key string) {
				r.MarkLeavePending(key, testPreparation("first"))
				r.ClearLeave(key)
			},
			want: FederationReplicaIdle,
		},
		{
			name: "released preparation is idle again",
			apply: func(r *federationReplicaRegistry, key string) {
				r.MarkLeavePending(key, testPreparation("first"))
				r.releasePreparedLeave(key, testPreparation("first"))
			},
			want: FederationReplicaIdle,
		},
		{
			name: "released retry of a completed leave is left again",
			apply: func(r *federationReplicaRegistry, key string) {
				r.MarkLeft(key)
				r.MarkLeavePending(key, testPreparation("first"))
				r.releasePreparedLeave(key, testPreparation("first"))
			},
			want: FederationReplicaLeft,
		},
		{
			name: "releasing one of two preparations stays pending",
			apply: func(r *federationReplicaRegistry, key string) {
				r.MarkLeavePending(key, testPreparation("first"))
				r.MarkLeavePending(key, testPreparation("second"))
				r.releasePreparedLeave(key, testPreparation("first"))
				r.releasePreparedLeave(key, testPreparation("first"))
				r.releasePreparedLeave(key, testPreparation("unknown-preparation"))
			},
			want: FederationReplicaLeavePending,
		},
		{
			name: "a failed retry of a preparation keeps its earlier hold",
			apply: func(r *federationReplicaRegistry, key string) {
				r.MarkLeavePending(key, testPreparation("first"))
				r.MarkLeavePending(key, testPreparation("first"))
				r.releaseFailedPrepare(key, testPreparation("first"))
			},
			want: FederationReplicaLeavePending,
		},
		{
			name: "releasing a retried preparation drops every hold",
			apply: func(r *federationReplicaRegistry, key string) {
				r.MarkLeavePending(key, testPreparation("first"))
				r.MarkLeavePending(key, testPreparation("first"))
				r.releasePreparedLeave(key, testPreparation("first"))
			},
			want: FederationReplicaIdle,
		},
		{
			name: "successful ensure clears a completed leave",
			apply: func(r *federationReplicaRegistry, key string) {
				r.MarkLeft(key)
				r.ClearLeave(key)
			},
			want: FederationReplicaIdle,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := newTestFederationReplicaRegistry()
			tc.apply(registry, "key")
			assert.Equal(t, tc.want, registry.State("key"))
		})
	}
}

func TestFederationReplicaRegistryForgetsIdleKeys(t *testing.T) {
	registry := newTestFederationReplicaRegistry()
	registry.MarkLeavePending("key", testPreparation("first"))
	registry.ClearLeave("key")
	assert.Empty(t, registry.transitions,
		"an idle key with nothing in flight must not retain a record")

	finish := registry.RegisterHubOperationLocked("key")
	registry.MarkLeft("key")
	finish()
	assert.Equal(t, FederationReplicaLeft, registry.State("key"),
		"draining the last operation must not discard leave state")
}

func TestFederationReplicaRegistryBlocksEntryPerLeaveState(t *testing.T) {
	for _, tc := range []struct {
		name    string
		apply   func(r *federationReplicaRegistry, key string)
		message string
	}{
		{
			name:  "idle admits new hub operations",
			apply: func(*federationReplicaRegistry, string) {},
		},
		{
			name: "prepared leave blocks with the pending message",
			apply: func(r *federationReplicaRegistry, key string) {
				r.MarkLeavePending(key, testPreparation("first"))
			},
			message: "explicit federation leave is pending",
		},
		{
			name: "completed leave blocks with the left message",
			apply: func(r *federationReplicaRegistry, key string) {
				r.MarkLeft(key)
			},
			message: "federation mapping was explicitly left",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := newTestFederationReplicaRegistry()
			tc.apply(registry, "key")
			err := registry.LeaveBlockedError("key")
			if tc.message == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrFederationReplicaLeavePending)
			assert.EqualError(t, err, tc.message)
		})
	}
}

func TestFederationReplicaRegistryDrainSignalTracksInFlightOperations(t *testing.T) {
	registry := newTestFederationReplicaRegistry()
	_, waiting := registry.drainSignal("key")
	assert.False(t, waiting, "nothing in flight must not require a wait")

	first := registry.RegisterHubOperationLocked("key")
	second := registry.RegisterHubOperationLocked("key")
	drained, waiting := registry.drainSignal("key")
	require.True(t, waiting)

	first()
	first()
	select {
	case <-drained:
		require.FailNow(t, "drain closed while an operation was still in flight")
	default:
	}

	second()
	select {
	case <-drained:
	default:
		require.FailNow(t, "drain did not close after the last operation finished")
	}

	_, waiting = registry.drainSignal("key")
	assert.False(t, waiting, "a fully drained key must not require a wait")

	registry.RegisterHubOperationLocked("key")
	reopened, waiting := registry.drainSignal("key")
	require.True(t, waiting)
	select {
	case <-reopened:
		require.FailNow(t, "a newly registered operation reused the closed drain channel")
	default:
	}
}
