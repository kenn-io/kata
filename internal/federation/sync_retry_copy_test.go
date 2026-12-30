package federation

import (
	"context"
	"encoding/json/v2"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

type fakeSyncRetryStore struct {
	saves    [][]byte
	err      error
	bindings []db.FederationBinding
	lists    int
}

func (f *fakeSyncRetryStore) SaveFederationSyncRetries(_ context.Context, data []byte) error {
	if f.err != nil {
		return f.err
	}
	f.saves = append(f.saves, data)
	return nil
}

func (f *fakeSyncRetryStore) ListFederationBindings(context.Context) ([]db.FederationBinding, error) {
	f.lists++
	return f.bindings, nil
}

func TestSyncRetrySnapshotCoversHubPauses(t *testing.T) {
	retries := newSyncRetries(func(time.Duration) time.Duration { return 0 })
	retries.hubs["hub"] = hubRetry{status: 429, nextAttemptAt: time.Now().Add(time.Hour)}
	bindings := []db.FederationBinding{
		{ProjectID: 1, Role: db.FederationRoleSpoke, HubURL: "hub"},
		{ProjectID: 2, Role: db.FederationRoleSpoke, HubURL: "hub"},
		{ProjectID: 3, Role: db.FederationRoleHub, HubURL: "hub"},
		{ProjectID: 4, Role: db.FederationRoleSpoke, HubURL: "hub", RelayConfig: &db.RelayBindingConfig{}},
	}
	got := retries.snapshot(bindings)
	require.Len(t, got, 2)
	require.Contains(t, got, int64(1))
	require.Contains(t, got, int64(2))
}

func TestSyncRetryCopierWritesOnlyChanges(t *testing.T) {
	ctx := t.Context()
	retries := newSyncRetries(func(time.Duration) time.Duration { return 0 })
	store := &fakeSyncRetryStore{bindings: []db.FederationBinding{{ProjectID: 1, Role: db.FederationRoleSpoke}, {ProjectID: 2, Role: db.FederationRoleSpoke}}}
	var reported []error
	copyRetries := newSyncRetryCopier(store, retries, func(err error) { reported = append(reported, err) })

	copyRetries(ctx)
	require.Empty(t, store.saves, "an empty set writes nothing")
	require.Zero(t, store.lists, "an idle copier does not list bindings")

	retries.states[1] = syncRetry{Reason: syncRetryRefused, HTTPStatus: 403, Failures: 1, NextAttemptAt: time.Now().Add(time.Hour).UTC()}
	copyRetries(ctx)
	copyRetries(ctx)
	require.Len(t, store.saves, 1, "an unchanged set writes once")
	var decoded map[int64]api.FederationSyncRetry
	err := json.Unmarshal(store.saves[0], &decoded)
	require.NoError(t, err)
	require.Equal(t, retries.states[1].FederationSyncRetry, decoded[1])

	state := retries.states[1]
	state.Failures = 2
	retries.states[1] = state
	copyRetries(ctx)
	require.Len(t, store.saves, 2)

	delete(retries.states, 1)
	copyRetries(ctx)
	require.Len(t, store.saves, 3)
	require.Empty(t, store.saves[2], "an emptied set removes the copy")
	lists := store.lists
	copyRetries(ctx)
	require.Len(t, store.saves, 3)
	require.Equal(t, lists, store.lists, "the copier becomes idle after clearing the copy")

	store.err = errors.New("write failed")
	retries.states[2] = syncRetry{Reason: syncRetryRefused, Failures: 1, NextAttemptAt: time.Now().Add(time.Hour)}
	copyRetries(ctx)
	copyRetries(ctx)
	require.Len(t, reported, 2, "each failed save is reported")
	store.err = nil
	copyRetries(ctx)
	require.Len(t, store.saves, 4, "the next tick retries a failed save")
	copyRetries(ctx)
	require.Len(t, store.saves, 4)
}

type blockingSyncRetryStore struct {
	saving  chan struct{}
	release chan struct{}
}

func (b *blockingSyncRetryStore) SaveFederationSyncRetries(ctx context.Context, _ []byte) error {
	select {
	case b.saving <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	return nil
}

func (b *blockingSyncRetryStore) ListFederationBindings(context.Context) ([]db.FederationBinding, error) {
	return []db.FederationBinding{{ProjectID: 1, Role: db.FederationRoleSpoke}}, nil
}

// A saved-status write that hangs must not stop the monitor from checking the
// lease, or a leader that lost its lease keeps syncing until the write ends.
func TestSyncRetryCopierBlockedSaveDoesNotDelayLeaseChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &blockingSyncRetryStore{saving: make(chan struct{}, 1), release: make(chan struct{})}
		t.Cleanup(func() { close(store.release) })
		retries := newSyncRetries(func(time.Duration) time.Duration { return 0 })
		retries.states[1] = syncRetry{Reason: syncRetryRefused, Failures: 1, NextAttemptAt: time.Now().Add(time.Hour)}
		afterCheck := newSyncRetryCopier(store, retries, nil)

		ctx, cancel := context.WithCancelCause(t.Context())
		checks := make(chan struct{}, 16)
		validate := func(context.Context) error {
			checks <- struct{}{}
			return nil
		}
		done := make(chan error, 1)
		go func() { done <- monitorFederationRunnerLease(ctx, cancel, validate, afterCheck) }()
		t.Cleanup(func() {
			cancel(context.Canceled)
			require.NoError(t, <-done)
		})

		<-checks
		<-store.saving
		for len(checks) > 0 {
			<-checks
		}
		select {
		case <-checks:
		case <-time.After(5 * time.Second): // failure guard only; the test asserts no duration
			t.Fatal("lease checks stopped while a saved-status write was blocked")
		}
	})
}
