package dbtest

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// Malformed run evidence is refused as invalid input before anything is
// stored, so a later read of the same run UID finds nothing.
func checkRunObservationValidation(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	job, _ := nativeFederationDefinitions(t, store, project)
	started := time.Date(2026, 10, 6, 9, 0, 0, 0, time.UTC)
	ended := started.Add(-time.Second)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Real issue", Author: "worker"})
	require.NoError(t, err)
	overflowUTC, err := time.Parse(time.RFC3339, "9999-12-31T23:30:00-01:00")
	require.NoError(t, err)
	underflowUTC, err := time.Parse(time.RFC3339, "0000-01-01T00:30:00+01:00")
	require.NoError(t, err)
	longKey := strings.Repeat("k", 1025)
	longLabel := strings.Repeat("l", 257)
	for _, tc := range []struct {
		name   string
		mutate func(*db.ObserveCronRun)
	}{
		{name: "end before start", mutate: func(in *db.ObserveCronRun) { in.StartedAt, in.EndedAt = &started, &ended }},
		{name: "started_at overflows UTC year 9999", mutate: func(in *db.ObserveCronRun) { in.StartedAt = &overflowUTC }},
		{name: "ended_at underflows UTC year 0000", mutate: func(in *db.ObserveCronRun) { in.EndedAt = &underflowUTC }},
		{name: "occurrence key over 1024 characters", mutate: func(in *db.ObserveCronRun) { in.OccurrenceKey = &longKey }},
		{name: "executor label over 256 bytes", mutate: func(in *db.ObserveCronRun) { in.ExecutorLabel = &longLabel }},
		{name: "teammate over 256 bytes", mutate: func(in *db.ObserveCronRun) { in.Teammate = &longLabel }},
		{name: "unknown status", mutate: func(in *db.ObserveCronRun) { in.Status = "paused" }},
		{name: "skipped without end time", mutate: func(in *db.ObserveCronRun) { in.Status = "skipped" }},
		{name: "skipped with start time", mutate: func(in *db.ObserveCronRun) { in.Status, in.StartedAt, in.EndedAt = "skipped", &started, &started }},
		{name: "skipped with issue", mutate: func(in *db.ObserveCronRun) {
			in.Status, in.IssueUID, in.EndedAt = "skipped", &issue.UID, &started
		}},
		{name: "job without definition event", mutate: func(in *db.ObserveCronRun) { in.DefinitionEventUID = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runUID, err := uid.New()
			require.NoError(t, err)
			in := db.ObserveCronRun{
				ProjectID: project.ID, UID: runUID, JobUID: &job.UID,
				DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker",
				Status: "succeeded", Summary: cron.Summary{Version: 1},
			}
			_, err = store.ObserveCronRun(ctx, in)
			require.NoError(t, err, "the unmodified observation is valid")

			rejectedUID, err := uid.New()
			require.NoError(t, err)
			in.UID = rejectedUID
			tc.mutate(&in)
			_, err = store.ObserveCronRun(ctx, in)
			require.ErrorIs(t, err, cron.ErrInvalid)
			if tc.name == "skipped with issue" {
				require.ErrorContains(t, err, "a skipped run cannot reference an issue")
			}
			_, err = store.CronRun(ctx, project.ID, rejectedUID)
			require.ErrorIs(t, err, db.ErrNotFound, "a rejected observation stores nothing")
		})
	}
	return nil
}
