package dbtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// A skipped run is a final status recorded directly: it keeps its decision
// time, never gains a start or an issue, and fences peers lacking its feature.
func checkSkippedRunRoundTrip(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	job, _ := nativeFederationDefinitions(t, store, project)
	runUID, err := uid.New()
	require.NoError(t, err)
	decided := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	summary := cron.Summary{Version: 1, Message: "reason: overlap"}
	result, err := store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: runUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "skipped", Summary: summary, EndedAt: &decided})
	require.NoError(t, err)
	require.Equal(t, "skipped", result.Run.Status)
	require.Nil(t, result.Run.StartedAt)
	require.Nil(t, result.Run.IssueUID)
	require.NotNil(t, result.Run.EndedAt)
	require.True(t, decided.Equal(*result.Run.EndedAt))
	require.Len(t, result.Events, 1)
	required, err := db.PayloadRequiredFeatures(result.Events[0].Type, result.Events[0].Payload)
	require.NoError(t, err)
	require.Contains(t, required, db.CronRunSkippedEventFeature)

	got, err := store.CronRun(ctx, project.ID, runUID)
	require.NoError(t, err)
	require.Equal(t, "skipped", got.Status)
	require.Equal(t, summary, got.Summary)

	return nil
}
