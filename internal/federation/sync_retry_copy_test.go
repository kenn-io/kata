package federation

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
)

type fakeSyncRetryStore struct {
	saves [][]byte
	err   error
}

func (f *fakeSyncRetryStore) SaveFederationSyncRetries(_ context.Context, data []byte) error {
	if f.err != nil {
		return f.err
	}
	f.saves = append(f.saves, data)
	return nil
}

func TestSyncRetrySnapshotCoversHubPauses(t *testing.T) {
	retries := newSyncRetries(func(time.Duration) time.Duration { return 0 })
	now := time.Now()
	later := now.Add(time.Hour)
	retries.hubs["hub"] = hubRetry{status: 429, nextAttemptAt: later}
	retries.hubs["gone"] = hubRetry{status: 503, nextAttemptAt: now.Add(-time.Minute)}
	retries.projectHubs = map[int64]string{1: "hub", 2: "hub", 3: "gone", 4: ""}
	retries.states[2] = syncRetry{
		Reason: syncRetryUnavailable, HTTPStatus: 500, Failures: 2, NextAttemptAt: now.Add(time.Minute),
	}

	got := retries.snapshot()
	require.Len(t, got, 2, "a pause that ended and a project with no hold drop out")
	require.Equal(t, api.FederationSyncRetry{Reason: syncRetryUnavailable, HTTPStatus: 429, NextAttemptAt: later}, got[1])
	require.Equal(t, later, got[2].NextAttemptAt, "an earlier schedule moves to the pause's end")
	require.Equal(t, 2, got[2].Failures)
}

func TestSyncRetryCopierWritesOnlyChanges(t *testing.T) {
	ctx := t.Context()
	retries := newSyncRetries(func(time.Duration) time.Duration { return 0 })
	store := &fakeSyncRetryStore{}
	var reported []error
	copyRetries := newSyncRetryCopier(store, retries, func(err error) { reported = append(reported, err) })

	copyRetries(ctx)
	require.Len(t, store.saves, 1, "the first save replaces a former leader's row, even when empty")
	require.Empty(t, store.saves[0])
	copyRetries(ctx)
	require.Len(t, store.saves, 1)

	retries.states[1] = syncRetry{Reason: syncRetryRefused, HTTPStatus: 403, Failures: 1, NextAttemptAt: time.Now().Add(time.Hour).UTC()}
	copyRetries(ctx)
	copyRetries(ctx)
	require.Len(t, store.saves, 2, "an unchanged set writes once")
	decoded, err := api.DecodeSyncRetries(store.saves[1])
	require.NoError(t, err)
	require.Equal(t, retries.states[1].FederationSyncRetry, decoded[1])

	state := retries.states[1]
	state.Failures = 2
	retries.states[1] = state
	copyRetries(ctx)
	require.Len(t, store.saves, 3)

	delete(retries.states, 1)
	copyRetries(ctx)
	require.Len(t, store.saves, 4)
	require.Empty(t, store.saves[3], "an emptied set removes the copy")
	copyRetries(ctx)
	require.Len(t, store.saves, 4)

	store.err = errors.New("write failed")
	retries.states[2] = syncRetry{Reason: syncRetryRefused, Failures: 1}
	copyRetries(ctx)
	copyRetries(ctx)
	require.Len(t, reported, 1, "only the first failure in a row is reported")
	store.err = nil
	copyRetries(ctx)
	require.Len(t, store.saves, 5, "the next tick retries a failed save")
	copyRetries(ctx)
	require.Len(t, store.saves, 5)
}

func TestMonitorFederationRunnerLeaseRunsWithoutAfterCheck(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	checked := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- monitorFederationRunnerLease(ctx, cancel, func(context.Context) error {
			select {
			case checked <- struct{}{}:
			default:
			}
			return nil
		}, nil)
	}()
	<-checked
	cancel(context.Canceled)
	require.NoError(t, <-done)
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

// A saved-status write that hangs must not stop the monitor from checking the
// lease, or a leader that lost its lease keeps syncing until the write ends.
func TestSyncRetryCopierBlockedSaveDoesNotDelayLeaseChecks(t *testing.T) {
	store := &blockingSyncRetryStore{saving: make(chan struct{}, 1), release: make(chan struct{})}
	t.Cleanup(func() { close(store.release) })
	retries := newSyncRetries(func(time.Duration) time.Duration { return 0 })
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
		<-done
	})

	<-checks
	<-store.saving
	select {
	case <-checks:
	case <-time.After(5 * time.Second): // failure guard only; the test asserts no duration
		t.Fatal("lease checks stopped while a saved-status write was blocked")
	}
}
