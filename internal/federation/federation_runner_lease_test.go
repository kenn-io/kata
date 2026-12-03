package federation

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestRunnerRetriesLeaseAcquisition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failure := &pgconn.PgError{Code: "53300", Message: "too many connections"}
		store := &blockingLeaseStore{failure: failure, failures: 3, passStarted: make(chan struct{}), released: make(chan struct{})}
		var reported []error
		runner := &Runner{DB: store, Interval: time.Hour, OnError: func(err error) { reported = append(reported, err) }}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- runner.Run(ctx) }()
		start := time.Now()
		for _, wait := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
			synctest.Wait()
			select {
			case err := <-done:
				t.Fatalf("runner stopped after lease refusal: %v", err)
			default:
			}
			time.Sleep(wait)
		}
		synctest.Wait()
		require.Equal(t, []time.Duration{0, time.Second, 3 * time.Second, 7 * time.Second}, elapsedAttempts(start, store.attempts))
		require.Len(t, reported, 3)
		for i, wait := range []string{"1s", "2s", "4s"} {
			assert.ErrorIs(t, reported[i], failure)
			assert.Contains(t, reported[i].Error(), "trying again in "+wait)
		}
		select {
		case <-store.passStarted:
		default:
			t.Fatal("federation pass did not start")
		}
		store.failures = 1
		store.lost.Store(true)
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		require.Len(t, store.attempts, 5)
		require.Contains(t, reported[len(reported)-1].Error(), "trying again in 1s")
		cancel()
		assert.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestRunnerLeaseRetryLimitAndCancellation(t *testing.T) {
	for _, code := range []string{"53300", "28P01"} {
		t.Run(code, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &blockingLeaseStore{failure: &pgconn.PgError{Code: code}, failures: -1}
				reported := make(chan error, 10)
				runner := &Runner{DB: store, OnError: func(err error) { reported <- err }}
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() { done <- runner.Run(ctx) }()
				for _, wait := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, time.Minute, time.Minute} {
					synctest.Wait()
					select {
					case err := <-done:
						t.Fatalf("runner stopped after lease refusal: %v", err)
					default:
					}
					require.Contains(t, (<-reported).Error(), "trying again in "+wait.String())
					time.Sleep(wait)
				}
				synctest.Wait()
				require.Len(t, store.attempts, 9)
				before := time.Now()
				cancel()
				assert.ErrorIs(t, <-done, context.Canceled)
				assert.Equal(t, before, time.Now())
			})
		})
	}
}

func TestRunnerLeaseRetryAfterStandby(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &blockingLeaseStore{failure: errors.New("lease refused"), failures: -1, standbyAttempt: 2}
		reported := make(chan error, 4)
		runner := &Runner{DB: store, OnError: func(err error) { reported <- err }}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- runner.Run(ctx) }()
		for _, wait := range []string{"1s", "1s", "2s"} {
			require.Contains(t, (<-reported).Error(), "trying again in "+wait)
		}
		cancel()
		assert.ErrorIs(t, <-done, context.Canceled)
	})
}

func elapsedAttempts(start time.Time, attempts []time.Time) []time.Duration {
	elapsed := make([]time.Duration, len(attempts))
	for i, at := range attempts {
		elapsed[i] = at.Sub(start)
	}
	return elapsed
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
	lost           atomic.Bool
	startOnce      sync.Once
	releaseOnce    sync.Once
	passStarted    chan struct{}
	released       chan struct{}
	failure        error
	failures       int
	attempts       []time.Time
	standbyAttempt int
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

func (s *blockingLeaseStore) AcquireFederationRunnerLease(ctx context.Context) (func() error, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	s.attempts = append(s.attempts, time.Now())
	if s.failures != 0 {
		if s.failures > 0 {
			s.failures--
		}
		return nil, len(s.attempts) == s.standbyAttempt, s.failure
	}
	return func() error {
		s.releaseOnce.Do(func() { close(s.released) })
		return nil
	}, false, nil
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
