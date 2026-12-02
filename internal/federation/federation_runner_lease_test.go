package federation

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
)

func TestArtifactDownloadStopsBetweenChunksOnLeaseLoss(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		count := len(r.URL.Query()["artifact_digest"])
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"stream":"artifacts","envelopes":[],"artifacts":[%s]}`, strings.TrimSuffix(strings.Repeat("{},", count), ","))
	}))
	t.Cleanup(server.Close)
	remote, err := NewClient(t.Context(), server.URL, "token", client.Opts{})
	require.NoError(t, err)
	digests := make([]string, 32)
	for i := range digests {
		digests[i] = fmt.Sprintf("%064x", i)
	}
	var checks int
	_, err = remote.downloadRelayArtifacts(t.Context(), 1, 1, digests, func(context.Context) error {
		checks++
		if checks > 1 {
			return errTestFederationLeaseLost
		}
		return nil
	})
	require.ErrorIs(t, err, errTestFederationLeaseLost)
	require.Equal(t, int32(1), requests.Load())
	require.Equal(t, 2, checks)
}

func TestRunnerCancelsInFlightPassWhenLeaseIsLost(t *testing.T) {
	store := &blockingLeaseStore{
		passStarted: make(chan struct{}),
		released:    make(chan struct{}),
	}
	runnerErrors := make(chan error, 1)
	var errorOnce sync.Once
	runner := &Runner{DB: store, Interval: time.Hour, OnError: func(err error) {
		errorOnce.Do(func() { runnerErrors <- err })
	}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx) }()

	select {
	case <-store.passStarted:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "federation pass did not start")
	}
	store.lost.Store(true)
	select {
	case <-store.released:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "lease loss did not cancel the in-flight pass")
	}
	select {
	case err := <-runnerErrors:
		assert.ErrorIs(t, err, errTestFederationLeaseLost)
	case <-time.After(2 * time.Second):
		require.FailNow(t, "lease loss was not reported")
	}

	cancel()
	assert.ErrorIs(t, <-done, context.Canceled)
}

func TestLeadershipLossDoesNotWriteFederationSyncError(t *testing.T) {
	for _, syncErr := range []error{
		errors.Join(errFederationRunnerLeaseInvalid, errTestFederationLeaseLost),
		context.Canceled,
	} {
		store := &syncErrorRecordingStore{}
		err := recordFederationSyncError(t.Context(), store, 42, syncErr)

		assert.ErrorIs(t, err, syncErr)
		assert.Zero(t, store.writes.Load(), "a former leader must not update shared sync status")
	}
}

var errTestFederationLeaseLost = errors.New("test federation lease lost")

type blockingLeaseStore struct {
	db.Storage
	lost        atomic.Bool
	startOnce   sync.Once
	releaseOnce sync.Once
	passStarted chan struct{}
	released    chan struct{}
}

type syncErrorRecordingStore struct {
	db.Storage
	writes atomic.Int64
}

func (s *syncErrorRecordingStore) RecordFederationSyncError(
	context.Context, int64, error, time.Time,
) error {
	s.writes.Add(1)
	return nil
}

func (s *blockingLeaseStore) AcquireFederationRunnerLease(ctx context.Context) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return func() error {
		s.releaseOnce.Do(func() { close(s.released) })
		return nil
	}, nil
}

func (s *blockingLeaseStore) ValidateFederationRunnerLease(context.Context) error {
	if s.lost.Load() {
		return errTestFederationLeaseLost
	}
	return nil
}

func (s *blockingLeaseStore) ListFederationBindings(ctx context.Context) ([]db.FederationBinding, error) {
	s.startOnce.Do(func() { close(s.passStarted) })
	<-ctx.Done()
	return nil, ctx.Err()
}
