package crontest

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/uid"
)

// A skipped run is created skipped and final: it carries its decision time
// without a start or an issue, no existing run becomes skipped, and a skipped
// run never takes another status. Peers lacking its feature are fenced.
func checkSkippedRunRoundTrip(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	job, _ := dbtest.NativeFederationDefinitions(t, store, project)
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
	required, err := feddb.PayloadRequiredFeatures(result.Events[0].Type, result.Events[0].Payload)
	require.NoError(t, err)
	require.Contains(t, required, feddb.CronRunSkippedEventFeature)

	got, err := store.CronRun(ctx, project.ID, runUID)
	require.NoError(t, err)
	require.Equal(t, "skipped", got.Status)
	require.Equal(t, summary, got.Summary)

	// An identical retry replays; any other change to a skipped run conflicts.
	retry, err := store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: runUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "skipped", Summary: summary, EndedAt: &decided})
	require.NoError(t, err)
	require.True(t, retry.Replayed)
	require.Empty(t, retry.Events)
	started := decided.Add(-time.Minute)
	_, err = store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: runUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "succeeded", Summary: summary, StartedAt: &started, EndedAt: &decided, ExpectedRevision: got.Revision})
	require.ErrorIs(t, err, db.ErrCronConflict, "a skipped run never takes another status")
	revisedSummary := cron.Summary{Version: 1, Message: "reason: other"}
	revised, err := store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: runUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "skipped", Summary: revisedSummary, EndedAt: &decided, ExpectedRevision: got.Revision})
	require.NoError(t, err, "a skipped run's own evidence may still be revised")
	require.False(t, revised.Replayed)
	stored, err := store.CronRun(ctx, project.ID, runUID)
	require.NoError(t, err)
	require.Equal(t, revisedSummary, stored.Summary)
	require.Greater(t, stored.Revision, got.Revision)

	// No existing run becomes skipped.
	runningUID, err := uid.New()
	require.NoError(t, err)
	running, err := store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: runningUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "running", Summary: cron.Summary{Version: 1}, StartedAt: &started})
	require.NoError(t, err)
	_, err = store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: runningUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "skipped", Summary: summary, EndedAt: &decided, ExpectedRevision: running.Run.Revision})
	require.ErrorIs(t, err, db.ErrCronConflict)
	again, err := store.CronRun(ctx, project.ID, runningUID)
	require.NoError(t, err)
	require.Equal(t, "running", again.Status)
	require.Equal(t, running.Run.Revision, again.Revision)

	// The status filter selects any of the named statuses.
	for _, tc := range []struct {
		statuses []string
		want     int
	}{
		{nil, 2},
		{[]string{"skipped"}, 1},
		{[]string{"running"}, 1},
		{[]string{"running", "skipped"}, 2},
		{[]string{"succeeded", "failed"}, 0},
	} {
		page, err := store.ListCronRuns(ctx, db.CronRunList{ProjectID: project.ID, Statuses: tc.statuses})
		require.NoError(t, err)
		require.Len(t, page, tc.want, "%v", tc.statuses)
	}
	first, err := store.ListCronRuns(ctx, db.CronRunList{ProjectID: project.ID, Statuses: []string{"running", "skipped"}, Limit: 1})
	require.NoError(t, err)
	require.Len(t, first, 1)
	second, err := store.ListCronRuns(ctx, db.CronRunList{ProjectID: project.ID, Statuses: []string{"running", "skipped"}, Limit: 1, BeforeUID: first[0].UID})
	require.NoError(t, err)
	require.Len(t, second, 1)
	require.NotEqual(t, first[0].UID, second[0].UID)

	// The project probe reports the feature while a skipped run exists.
	postgres := strings.Contains(fmt.Sprintf("%T", store), "pgstore")
	features, err := feddb.ProjectRequiredEventFeatures(ctx, store.(dbtest.RecurringProbeQuerier), project.UID, postgres)
	require.NoError(t, err)
	require.Contains(t, features, feddb.CronRunSkippedEventFeature)
	other, err := store.CreateProject(ctx, "no-skipped-project")
	require.NoError(t, err)
	otherJob, _ := dbtest.NativeFederationDefinitions(t, store, other)
	_, err = store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: other.ID, UID: dbtest.MustUID(t), JobUID: &otherJob.UID, DefinitionEventUID: &otherJob.DefinitionEventUID, Actor: "worker", Status: "succeeded", Summary: cron.Summary{Version: 1}, StartedAt: &started, EndedAt: &decided})
	require.NoError(t, err)
	features, err = feddb.ProjectRequiredEventFeatures(ctx, store.(dbtest.RecurringProbeQuerier), other.UID, postgres)
	require.NoError(t, err)
	require.NotContains(t, features, feddb.CronRunSkippedEventFeature)
	return nil
}
