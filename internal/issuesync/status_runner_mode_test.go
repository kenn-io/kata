package issuesync

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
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
	var pages []int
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
	status, err := s.IssueSyncStatusByProject(t.Context(), b.ProjectID)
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

type outboundTestAdapter struct{ *statusTestAdapter }

func (*outboundTestAdapter) Provider() string { return "roam-research" }

func TestStatusRunnerOutboundDeliversOnlyPending(t *testing.T) {
	ctx := t.Context()
	s := testStore(t)
	b := testBinding(t, s, "example-project", "roam-research")
	at := time.Now().UTC().Truncate(time.Millisecond)
	b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
		ProjectID: b.ProjectID, Provider: b.Provider, SourceKey: b.SourceKey, RemoteID: b.RemoteID,
		DisplayName: b.DisplayName, Config: []byte(`{"status_sync":"outbound"}`), IntervalSeconds: 60,
	})
	require.NoError(t, err)
	project, err := s.ProjectByID(ctx, b.ProjectID)
	require.NoError(t, err)
	var ms []db.IssueStatusMapping
	for _, uid := range []string{"first", "second"} {
		issue, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: b.ProjectID, Title: uid, Author: "worker"})
		require.NoError(t, err)
		mapping, _, err := s.LinkIssueStatus(ctx, db.IssueStatusLinkParams{ProjectID: b.ProjectID, ProjectUID: project.UID, IssueID: issue.ID, IssueUID: issue.UID, Actor: "worker", ExternalID: uid, StaleBefore: at.Add(-time.Hour)})
		require.NoError(t, err)
		ms = append(ms, db.IssueStatusMapping{Mapping: mapping})
	}
	calls := 0
	run := &statusTestRun{
		read: func(context.Context, db.IssueStatusMapping) (StatusObservation, error) {
			t.Fatal("outbound must never sweep or import a remote change")
			return StatusObservation{}, nil
		},
		write: func(_ context.Context, _ db.IssueStatusMapping, desired string, admit func() error) (StatusObservation, error) {
			calls++
			switch calls {
			case 1:
				return StatusObservation{}, &StatusError{Message: "Desktop unavailable", RetryAfter: time.Minute}
			case 2:
				return StatusObservation{}, &StatusError{Message: "authentication failed", AuthFailure: true, RetryAfter: time.Minute}
			case 3:
				return StatusObservation{}, &StatusError{Message: "malformed block"}
			}
			require.Equal(t, "closed", desired)
			require.NoError(t, admit())
			return observed("closed", at), nil
		},
	}
	a := &outboundTestAdapter{statusAdapter(b, run)}
	r := NewRunner(RunnerConfig{Store: s, Adapter: a, Clock: func() time.Time { return at }})
	_, err = r.RunOnce(ctx, b.ID)
	require.NoError(t, err)
	require.Zero(t, calls)
	for _, m := range ms {
		_, _, _, err = s.CloseIssue(ctx, *m.Mapping.IssueID, "done", "worker", "Completed task", nil)
		require.NoError(t, err)
	}
	_, err = r.RunOnce(ctx, b.ID)
	require.ErrorContains(t, err, "Desktop unavailable")
	require.Equal(t, 1, calls)
	for _, m := range ms {
		require.NotNil(t, privateMapping(t, s, m).PendingEventUID)
	}
	at = at.Add(2 * time.Minute)
	_, err = r.RunOnce(ctx, b.ID)
	require.ErrorContains(t, err, "authentication failed")
	require.Equal(t, 2, calls)
	at = at.Add(2 * time.Minute)
	_, err = r.RunOnce(ctx, b.ID)
	require.ErrorContains(t, err, "malformed block")
	require.Equal(t, 4, calls)
	require.NotNil(t, privateMapping(t, s, ms[0]).PendingEventUID)
	require.Nil(t, privateMapping(t, s, ms[1]).PendingEventUID)
	at = at.Add(2 * time.Minute)
	_, err = r.RunOnce(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, 5, calls)
	for _, m := range ms {
		require.Nil(t, privateMapping(t, s, m).PendingEventUID)
	}
}
