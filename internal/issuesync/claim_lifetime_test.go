package issuesync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func claimAsAnotherDaemon(t *testing.T, s db.Storage, b db.IssueSyncBinding) (time.Time, bool) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Millisecond)
	_, claimed, err := s.ClaimIssueSyncBinding(t.Context(), b.ID, b.Provider, now, now.Add(-DefaultStaleLockTTL))
	require.NoError(t, err)
	return now, claimed
}

func TestRunnerClaimLastsWhileImportProgresses(t *testing.T) {
	for _, tc := range []struct {
		name      string
		statusErr error
		wantTaken bool
	}{
		{name: "progress renews the claim"},
		{name: "an uncertain status write keeps the original expiry", statusErr: &StatusError{Message: "write outcome unavailable", Ambiguous: true}, wantTaken: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := testStore(t)
				b := testBinding(t, s, "example-project", "synthetic")
				b, err := s.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: b.ProjectID, Provider: b.Provider, SourceKey: b.SourceKey, RemoteID: b.RemoteID, DisplayName: b.DisplayName, Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 300})
				require.NoError(t, err)
				start := time.Now().UTC().Truncate(time.Millisecond)
				taken := false
				a := &statusErrorTestAdapter{statusErr: tc.statusErr, testAdapter: &testAdapter{prepare: func(ctx context.Context, binding db.IssueSyncBinding, at time.Time) (Prepared, error) {
					for page := range 5 {
						time.Sleep(10 * time.Minute)
						ReportProgress(ctx, "issues", page+1, 0)
						if _, claimed := claimAsAnotherDaemon(t, s, binding); claimed {
							taken = true
							break
						}
					}
					return testPrepared(binding, at), nil
				}}}
				if tc.statusErr == nil {
					a.statusErr = &StatusError{Message: "status read blocked", Blocked: true}
				}

				result, err := NewRunner(RunnerConfig{Store: s, Adapter: a, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}).RunOnce(t.Context(), b.ID)

				require.Equal(t, tc.wantTaken, taken)
				if tc.wantTaken {
					require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
					return
				}
				require.ErrorIs(t, err, a.statusErr)
				require.Equal(t, 1, result.Import.Created)
				require.Nil(t, result.Status.SyncStartedAt)
				require.Equal(t, &start, result.Status.LastAttemptAt)
			})
		})
	}
}

type locatorImportAdapter struct{ *statusErrorTestAdapter }

func (*locatorImportAdapter) Provider() string { return "github" }

type slowLocatorStore struct {
	*sqlitestore.Store
	beforeSave func()
}

func (s *slowLocatorStore) SaveIssueStatusLocator(ctx context.Context, guard db.IssueSyncImportGuard, locator db.IssueStatusLocator) (bool, error) {
	s.beforeSave()
	return s.Store.SaveIssueStatusLocator(ctx, guard, locator)
}

func TestRunnerClaimLastsWhileIssueNumbersAreSaved(t *testing.T) {
	for _, tc := range []struct {
		name      string
		statusErr *StatusError
		wantTaken bool
	}{
		{name: "saved numbers renew the claim", statusErr: &StatusError{Message: "status read blocked", Blocked: true}},
		{name: "an uncertain status write keeps the original expiry", statusErr: &StatusError{Message: "write outcome unavailable", Ambiguous: true}, wantTaken: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := testStore(t)
				b := testBinding(t, s, "example-project", "github")
				b, err := s.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: b.ProjectID, Provider: b.Provider, SourceKey: b.SourceKey, RemoteID: b.RemoteID, DisplayName: b.DisplayName, Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 300})
				require.NoError(t, err)
				saves, taken := 0, false
				store := &slowLocatorStore{Store: s, beforeSave: func() {
					saves++
					time.Sleep(10 * time.Minute)
					if _, claimed := claimAsAnotherDaemon(t, s, b); claimed {
						taken = true
					}
				}}
				a := &locatorImportAdapter{&statusErrorTestAdapter{statusErr: tc.statusErr, testAdapter: &testAdapter{prepare: func(_ context.Context, binding db.IssueSyncBinding, at time.Time) (Prepared, error) {
					prepared := testPrepared(binding, at)
					for i := range 5 {
						prepared.Locators = append(prepared.Locators, db.IssueStatusLocator{ExternalID: fmt.Sprintf("issue-id:%d", i+1), Locator: strconv.Itoa(i + 1)})
					}
					return prepared, nil
				}}}}

				_, err = NewRunner(RunnerConfig{Store: store, Adapter: a, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}).RunOnce(t.Context(), b.ID)

				require.Equal(t, tc.wantTaken, taken)
				if tc.wantTaken {
					require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
				} else {
					require.ErrorIs(t, err, tc.statusErr)
					require.Equal(t, 5, saves)
				}
			})
		})
	}
}

// A hung run reports no progress, so another daemon may take its claim. When
// the old run wakes up, it must stop reading and must not import.
func TestRunnerStopsAfterLosingItsClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := testStore(t)
		b := testBinding(t, s, "example-project", "synthetic")
		var successor time.Time
		store := &failureStore{Storage: s}
		a := &testAdapter{prepare: func(ctx context.Context, binding db.IssueSyncBinding, at time.Time) (Prepared, error) {
			time.Sleep(DefaultStaleLockTTL + time.Second)
			var claimed bool
			successor, claimed = claimAsAnotherDaemon(t, s, binding)
			require.True(t, claimed)
			require.NoError(t, ctx.Err())
			ReportProgress(ctx, "issues", 100, 0)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			return testPrepared(binding, at), nil
		}}

		result, err := NewRunner(RunnerConfig{Store: store, Adapter: a, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}).RunOnce(t.Context(), b.ID)

		require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
		require.Zero(t, result.Import.Created)
		status, err := s.IssueSyncStatusByBinding(t.Context(), b.ID)
		require.NoError(t, err)
		require.Equal(t, &successor, status.SyncStartedAt)
		require.Empty(t, status.LastError)
	})
}

// outageStore fails every call the runner makes while the database is away.
type outageStore struct {
	db.Storage
	away atomic.Bool
}

var errDatabaseAway = errors.New("database is away")

func (s *outageStore) RecordIssueSyncSuccess(ctx context.Context, p db.IssueSyncSuccessParams) (db.IssueSyncStatus, error) {
	if s.away.Load() {
		return db.IssueSyncStatus{}, errDatabaseAway
	}
	return s.Storage.RecordIssueSyncSuccess(ctx, p)
}

func (s *outageStore) RecordIssueSyncError(ctx context.Context, p db.IssueSyncErrorParams) (db.IssueSyncStatus, error) {
	if s.away.Load() {
		return db.IssueSyncStatus{}, errDatabaseAway
	}
	return s.Storage.RecordIssueSyncError(ctx, p)
}

func (s *outageStore) ClaimIssueSyncBinding(ctx context.Context, id int64, provider string, now, staleBefore time.Time) (db.IssueSyncBinding, bool, error) {
	if s.away.Load() {
		return db.IssueSyncBinding{}, false, errDatabaseAway
	}
	return s.Storage.ClaimIssueSyncBinding(ctx, id, provider, now, staleBefore)
}

func (s *outageStore) ListDueIssueSyncBindings(ctx context.Context, provider string, now, staleBefore time.Time, limit int) ([]db.IssueSyncBinding, error) {
	if s.away.Load() {
		return nil, errDatabaseAway
	}
	return s.Storage.ListDueIssueSyncBindings(ctx, provider, now, staleBefore, limit)
}

func (s *outageStore) NextIssueSyncDue(ctx context.Context, provider string, staleBefore time.Time) (time.Time, error) {
	if s.away.Load() {
		return time.Time{}, errDatabaseAway
	}
	return s.Storage.NextIssueSyncDue(ctx, provider, staleBefore)
}

func TestRunnerSchedulerEndsRunAfterDatabaseReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &outageStore{Storage: testStore(t)}
		wake := make(chan struct{}, 1)
		interrupted := testBinding(t, s, "example-interrupted", "synthetic")
		a := &testAdapter{prepare: func(_ context.Context, binding db.IssueSyncBinding, at time.Time) (Prepared, error) {
			if binding.ID == interrupted.ID {
				s.away.Store(true)
			}
			return testPrepared(binding, at), nil
		}}
		r := NewRunner(RunnerConfig{Store: s, Adapter: a, Interval: 5 * time.Minute, Wake: wake, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		time.Sleep(40 * time.Second)
		synctest.Wait()
		status, err := s.IssueSyncStatusByBinding(t.Context(), interrupted.ID)
		require.NoError(t, err)
		require.NotNil(t, status.SyncStartedAt)
		s.away.Store(false)

		time.Sleep(time.Minute)
		synctest.Wait()

		status, err = s.IssueSyncStatusByBinding(t.Context(), interrupted.ID)
		require.NoError(t, err)
		require.Nil(t, status.SyncStartedAt)
		require.Contains(t, status.LastError, errDatabaseAway.Error())

		// A due project would end the interrupted run by itself, so add it only now.
		other := testBinding(t, s, "example-other", "synthetic")
		wake <- struct{}{}
		time.Sleep(time.Second)
		synctest.Wait()
		status, err = s.IssueSyncStatusByBinding(t.Context(), other.ID)
		require.NoError(t, err)
		require.NotNil(t, status.LastSuccessAt)
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}

// A manual run and the scheduler use separate runners with one shared tracker.
func TestRunnerOnceAfterDatabaseReturns(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		name := "failed run no longer blocks"
		if ambiguous {
			name = "uncertain write still waits"
		}
		t.Run(name, func(t *testing.T) {
			s := &outageStore{Storage: testStore(t)}
			b := testBinding(t, s, "example-project", "synthetic")
			b, err := s.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: b.ProjectID, Provider: b.Provider, SourceKey: b.SourceKey, RemoteID: b.RemoteID, DisplayName: b.DisplayName, Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 300})
			require.NoError(t, err)
			at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			clock := func() time.Time { return at }
			tracker := NewProgressTracker()
			failing := &statusErrorTestAdapter{statusErr: &StatusError{Message: "status pass failed", Ambiguous: ambiguous, Blocked: !ambiguous}, testAdapter: &testAdapter{prepare: func(_ context.Context, binding db.IssueSyncBinding, _ time.Time) (Prepared, error) {
				s.away.Store(true)
				return testPrepared(binding, at), nil
			}}}
			quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
			_, err = NewRunner(RunnerConfig{Store: s, Adapter: failing, Progress: tracker, Clock: clock, Logger: quiet}).RunOnce(t.Context(), b.ID)
			require.ErrorIs(t, err, errDatabaseAway)
			s.away.Store(false)
			at = at.Add(time.Minute)
			healthy := &statusErrorTestAdapter{statusErr: &StatusError{Message: "nothing to deliver", Blocked: true}, testAdapter: &testAdapter{prepare: func(_ context.Context, binding db.IssueSyncBinding, _ time.Time) (Prepared, error) {
				return testPrepared(binding, at), nil
			}}}

			result, err := NewRunner(RunnerConfig{Store: s, Adapter: healthy, Progress: tracker, Clock: clock, Logger: quiet}).RunOnce(t.Context(), b.ID)

			if ambiguous {
				require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
				status, err := s.IssueSyncStatusByBinding(t.Context(), b.ID)
				require.NoError(t, err)
				require.Contains(t, status.LastError, "status pass failed")
				return
			}
			require.ErrorIs(t, err, healthy.statusErr)
			require.Nil(t, result.Status.SyncStartedAt)
		})
	}
}
