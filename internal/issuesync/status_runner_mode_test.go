package issuesync

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/syncfixture"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestStatusRunnerOneWayKeepsContentDrivenStatus(t *testing.T) {
	s, b, ms, at := statusFixture(t, 1)
	b, err := s.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: b.ProjectID, Provider: b.Provider, SourceKey: b.SourceKey, RemoteID: b.RemoteID, DisplayName: b.DisplayName, Config: []byte(`{"status_sync":"one-way"}`), IntervalSeconds: 300})
	require.NoError(t, err)
	run := &statusTestRun{read: func(context.Context, db.IssueStatusMapping) (StatusObservation, error) {
		t.Fatal("one-way bindings take status from content imports")
		return StatusObservation{}, nil
	}, write: func(context.Context, db.IssueStatusMapping, string, func() error) (StatusObservation, error) {
		t.Fatal("one-way bindings never write status")
		return StatusObservation{}, nil
	}}
	a := statusAdapter(b, run)
	a.prepare = func(_ context.Context, b db.IssueSyncBinding, _ time.Time) (Prepared, error) {
		p := testPrepared(b, at)
		p.Batch.Items[0].ExternalID = ms[0].Mapping.ExternalID
		p.Batch.Items[0].Status = "closed"
		p.Batch.Items[0].ClosedReason = new("done")
		p.Batch.Items[0].ClosedAt = new(at)
		p.Batch.Items[0].UpdatedAt = at.Add(time.Hour)
		return p, nil
	}
	_, err = NewRunner(RunnerConfig{Store: s, Adapter: a, Clock: func() time.Time { return at }}).RunOnce(t.Context(), b.ID)
	require.NoError(t, err)
	issue, err := s.IssueByID(t.Context(), *ms[0].Mapping.IssueID)
	require.NoError(t, err)
	require.Equal(t, "closed", issue.Status)
}

type failingScanStore struct {
	*sqlitestore.Store
}

func (*failingScanStore) UpdateIssueStatusScan(context.Context, db.IssueSyncImportGuard, db.IssueStatusScanState) (db.IssueSyncBinding, error) {
	return db.IssueSyncBinding{}, db.ErrIssueSyncBindingChanged
}

func TestStatusRunnerFailedScanUpdateReleasesClaim(t *testing.T) {
	s, b, _, at := statusProviderFixture(t, 1, "github")
	var pages []LocatorCursor
	run := &locatorTestRun{pages: &pages, statusTestRun: &statusTestRun{read: func(context.Context, db.IssueStatusMapping) (StatusObservation, error) {
		return observed("open", at), nil
	}, write: func(context.Context, db.IssueStatusMapping, string, func() error) (StatusObservation, error) {
		t.Fatal("no pending intent")
		return StatusObservation{}, nil
	}}}
	a := &locatorTestAdapter{testAdapter: &testAdapter{prepare: func(_ context.Context, b db.IssueSyncBinding, _ time.Time) (Prepared, error) {
		return Prepared{Binding: b, Batch: db.ImportBatchParams{Actor: "github-sync"}}, nil
	}}, run: run}
	_, err := NewRunner(RunnerConfig{Store: &failingScanStore{Store: s}, Adapter: a, Clock: func() time.Time { return at }}).RunOnce(t.Context(), b.ID)
	require.ErrorIs(t, err, db.ErrIssueSyncBindingChanged)
	status, err := syncfixture.SingleIssueSyncStatus(t.Context(), s, b.ProjectID)
	require.NoError(t, err)
	require.Nil(t, status.SyncStartedAt, "the run must release its claim")
	require.NotNil(t, status.LastError)
}

func TestStatusRunnerSupersededIntentIsNotAFailure(t *testing.T) {
	s, b, ms, at := statusFixture(t, 1)
	_, _, _, err := s.CloseIssue(t.Context(), *ms[0].Mapping.IssueID, "done", "worker", "Completed task", nil)
	require.NoError(t, err)
	run := &statusTestRun{read: func(context.Context, db.IssueStatusMapping) (StatusObservation, error) {
		return observed("open", at), nil
	}, write: func(ctx context.Context, m db.IssueStatusMapping, _ string, admit func() error) (StatusObservation, error) {
		_, _, _, err := s.ReopenIssue(ctx, *m.Mapping.IssueID, "worker")
		require.NoError(t, err)
		return StatusObservation{}, admit()
	}}
	result, err := NewRunner(RunnerConfig{Store: s, Adapter: statusAdapter(b, run), Clock: func() time.Time { return at }}).RunOnce(t.Context(), b.ID)
	require.NoError(t, err, "a reopen that races a queued close is delivered on the next lap")
	require.NotNil(t, result.Status.LastSuccessAt)
	require.NotNil(t, privateMapping(t, s, ms[0]).PendingEventUID)
}

func TestStatusRunnerTwoWayDoesNotCapContentRun(t *testing.T) {
	s, b, _, at := statusFixture(t, 1)
	run := &statusTestRun{read: func(context.Context, db.IssueStatusMapping) (StatusObservation, error) {
		return observed("open", at), nil
	}, write: func(context.Context, db.IssueStatusMapping, string, func() error) (StatusObservation, error) {
		t.Fatal("no pending intent")
		return StatusObservation{}, nil
	}}
	a := statusAdapter(b, run)
	a.prepare = func(ctx context.Context, b db.IssueSyncBinding, _ time.Time) (Prepared, error) {
		_, bounded := ctx.Deadline()
		require.False(t, bounded, "content work keeps the provider's own run timeout")
		return Prepared{Binding: b, Batch: db.ImportBatchParams{Actor: "notion-sync"}}, nil
	}
	_, err := NewRunner(RunnerConfig{Store: s, Adapter: a, Clock: func() time.Time { return at }}).RunOnce(t.Context(), b.ID)
	require.NoError(t, err)
}

func TestStatusRunnerInvalidMappingDoesNotStopTheSweep(t *testing.T) {
	for name, corrupt := range map[string]string{
		"missing pending event": `UPDATE import_mappings SET pending_event_uid='01HZZZZZZZZZZZZZZZZZZZZZ99' WHERE id=$1`,
		"invalid observation":   `UPDATE import_mappings SET observed_status_at='invalid' WHERE id=$1`,
	} {
		t.Run(name, func(t *testing.T) {
			s, b, ms, at := statusFixture(t, 2)
			_, err := s.ExecContext(t.Context(), corrupt, ms[0].Mapping.ID)
			require.NoError(t, err)
			var read []int64
			run := &statusTestRun{read: func(_ context.Context, m db.IssueStatusMapping) (StatusObservation, error) {
				read = append(read, m.Mapping.ID)
				return observed("closed", at), nil
			}, write: func(context.Context, db.IssueStatusMapping, string, func() error) (StatusObservation, error) {
				t.Fatal("an unloadable mapping is never written")
				return StatusObservation{}, nil
			}}
			result, err := NewRunner(RunnerConfig{Store: s, Adapter: statusAdapter(b, run), Clock: func() time.Time { return at }}).RunOnce(t.Context(), b.ID)
			require.Error(t, err)
			require.True(t, IsBlockedStatusWarning(err), "invalid local state is reported without failing content")
			require.Equal(t, []int64{ms[1].Mapping.ID}, read)
			require.Equal(t, 1, result.StatusUpdated)
		})
	}
}

func TestStatusRunnerRateLimitStopsTheLapWithoutConsumingMappings(t *testing.T) {
	s, b, ms, at := statusFixture(t, 3)
	reads := 0
	run := &statusTestRun{read: func(context.Context, db.IssueStatusMapping) (StatusObservation, error) {
		reads++
		return StatusObservation{}, &StatusError{Message: "rate limited", HTTPStatus: 429, RetryAfter: time.Minute}
	}, write: func(context.Context, db.IssueStatusMapping, string, func() error) (StatusObservation, error) {
		t.Fatal("no pending intent")
		return StatusObservation{}, nil
	}}
	_, err := NewRunner(RunnerConfig{Store: s, Adapter: statusAdapter(b, run), Clock: func() time.Time { return at }}).RunOnce(t.Context(), b.ID)
	require.ErrorContains(t, err, "rate limited")
	require.Equal(t, 1, reads, "later mappings wait for the next run")
	b, err = s.IssueSyncBindingByID(t.Context(), b.ID)
	require.NoError(t, err)
	scan, err := db.DecodeIssueStatusScan(b.Config)
	require.NoError(t, err)
	require.Less(t, scan.Sweep.After, ms[0].Mapping.ID, "the rate-limited mapping is retried first")
}

func TestStatusRunnerSummarizesManyBlockedItems(t *testing.T) {
	s, b, _, at := statusFixture(t, 20)
	run := &statusTestRun{read: func(context.Context, db.IssueStatusMapping) (StatusObservation, error) {
		return StatusObservation{}, &StatusError{Message: "status read blocked", HTTPStatus: 403, Blocked: true}
	}, write: func(context.Context, db.IssueStatusMapping, string, func() error) (StatusObservation, error) {
		t.Fatal("no pending intent")
		return StatusObservation{}, nil
	}}
	result, err := NewRunner(RunnerConfig{Store: s, Adapter: statusAdapter(b, run), Clock: func() time.Time { return at }}).RunOnce(t.Context(), b.ID)
	require.Error(t, err)
	require.LessOrEqual(t, strings.Count(result.Status.LastError, "status read blocked"), 3)
	require.Contains(t, result.Status.LastError, "17 more")
}

// Plane and Twenty wait after a server error. One broken task must not hold
// back the others, and a provider that is down must not use up the whole run.
func TestStatusRunnerServerErrorsDoNotBlockOtherItems(t *testing.T) {
	for _, tc := range []struct {
		name       string
		closed     int
		broken     func(item int) bool
		retryAfter time.Duration
		wantTried  int
	}{
		{name: "one broken task", closed: 5, broken: func(item int) bool { return item == 0 }, retryAfter: 8 * time.Second, wantTried: 6},
		{name: "separate broken tasks", closed: 5, broken: func(item int) bool { return item%2 == 0 }, retryAfter: 8 * time.Second, wantTried: 6},
		{name: "provider down", closed: 6, broken: func(int) bool { return true }, retryAfter: time.Second, wantTried: 3},
		{name: "long delay requested", closed: 5, broken: func(int) bool { return true }, retryAfter: time.Minute, wantTried: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, b, ms, at := statusFixture(t, 6)
			items := map[int64]int{}
			for i, m := range ms {
				items[m.Mapping.ID] = i
				if i < tc.closed {
					_, _, _, err := s.CloseIssue(t.Context(), *m.Mapping.IssueID, "done", "worker", "Completed task", nil)
					require.NoError(t, err)
				}
			}
			tried, attempts := 0, map[int]int{}
			attempt := func(m db.IssueStatusMapping) (StatusObservation, error) {
				tried++
				attempts[items[m.Mapping.ID]]++
				if tc.broken(items[m.Mapping.ID]) {
					return StatusObservation{}, &StatusError{Message: "HTTP 500", HTTPStatus: 500, RetryAfter: tc.retryAfter}
				}
				return observed("closed", at), nil
			}
			run := &statusTestRun{read: func(_ context.Context, m db.IssueStatusMapping) (StatusObservation, error) {
				return attempt(m)
			}, write: func(_ context.Context, m db.IssueStatusMapping, _ string, admit func() error) (StatusObservation, error) {
				require.NoError(t, admit())
				return attempt(m)
			}}

			runner := NewRunner(RunnerConfig{Store: s, Adapter: statusAdapter(b, run), Clock: func() time.Time { return at }})
			_, err := runner.RunOnce(t.Context(), b.ID)

			first, issueErr := s.IssueByID(t.Context(), *ms[0].Mapping.IssueID)
			require.NoError(t, issueErr)
			require.ErrorContains(t, err, "status change for "+first.ShortID+" not sent: HTTP 500")
			require.Equal(t, tc.wantTried, tried)
			for i, m := range ms[:min(tc.wantTried, tc.closed)] {
				require.Equal(t, tc.broken(i), privateMapping(t, s, m).PendingEventUID != nil)
			}
			last, issueErr := s.IssueByID(t.Context(), *ms[5].Mapping.IssueID)
			require.NoError(t, issueErr)
			if tc.name == "one broken task" {
				require.Equal(t, "closed", last.Status, "changes from the provider still arrive")
			}
			if tc.name == "provider down" {
				// The second run tries the other tasks and ends its lap. The third starts over.
				for run := 2; run <= 3; run++ {
					_, err := runner.RunOnce(t.Context(), b.ID)
					require.ErrorContains(t, err, "HTTP 500", "run %d", run)
					require.Equal(t, 3*run, tried)
				}
				require.Equal(t, map[int]int{0: 2, 1: 2, 2: 2, 3: 1, 4: 1, 5: 1}, attempts)
			}
		})
	}
}
