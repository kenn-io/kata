package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

// Even a no-op gate is only an observation if its transaction finishes. A
// transaction failure must not be mislabeled as an ordinary missing-job gate.
func TestRecurringDecisionOnTransactionFailure(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	p, err := s.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	a := s.cronSQL()
	transact := a.Transact
	failure := errors.New("transaction finalization failed")
	a.Transact = func(ctx context.Context, run func(*sql.Tx) error) error {
		return transact(ctx, func(tx *sql.Tx) error {
			if err := run(tx); err != nil {
				return err
			}
			return failure
		})
	}
	out, err := a.DispatchRecurring(t.Context(), db.DispatchRecurringCronIn{ProjectID: p.ID, JobUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV"})
	require.ErrorIs(t, err, failure)
	require.Equal(t, cron.DispatchError, out.Reason)
	require.Empty(t, out.Events)
}

// Read transaction finalization failures after evaluation succeeds must surface
// as DispatchError rather than returning the tentative idle or missing-job gate.
func TestExplainRecurringOnReadTransactionFailure(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	p, err := s.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	parent, _, err := s.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: p.ID, Title: "Recurring parent", Author: "operator"})
	require.NoError(t, err)
	job, _, err := s.PutCronJob(t.Context(), db.PutCronJob{
		ProjectID: p.ID,
		Name:      "Review",
		Actor:     "operator",
		Definition: cron.JobDefinition{
			Version: 1,
			Kind:    "job",
			Enabled: true,
			Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 3600},
			Action:  cron.Action{Kind: "notify", Recipient: "operator"},
			Issue:   &cron.IssuePolicy{Kind: "per-run", ParentUID: parent.UID, Title: "Review"},
			Overlap: "allow",
			Catchup: "all",
		},
	})
	require.NoError(t, err)

	a := s.cronSQL()
	readTransact := a.ReadTransact
	failure := errors.New("read transaction commit failed")
	a.ReadTransact = func(ctx context.Context, run func(*sql.Tx) error) error {
		return readTransact(ctx, func(tx *sql.Tx) error {
			if err := run(tx); err != nil {
				return err
			}
			return failure
		})
	}
	for _, tc := range []struct {
		name   string
		jobUID string
	}{
		{"existing job", job.UID},
		{"missing job", "01ARZ3NDEKTSV4RRFFQ69G5FAV"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := a.ExplainRecurring(t.Context(), p.ID, tc.jobUID, time.Now().UTC())
			require.ErrorIs(t, err, failure)
			require.Equal(t, cron.DispatchError, out.Reason)
			require.Equal(t, cron.DispatchError.PublicDetail(), out.Detail)
		})
	}
}
