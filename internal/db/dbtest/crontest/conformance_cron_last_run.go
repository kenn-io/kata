package crontest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// Contract: single-project and fleet job reads carry each job's latest run by
// creation time, then UID, so an older run finishing later does not displace a
// newer one, and a job that never ran carries none.
func checkCronJobLastRun(t *testing.T, s db.Storage) error {
	ctx := t.Context()
	project, err := s.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	definition, err := cron.ParseJob([]byte(`{"version":1,"kind":"job","trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"Review"},"issue":{"kind":"per-run","title":"Review"},"overlap":"allow","catchup":"skip"}`))
	require.NoError(t, err)
	ran, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Ran", Actor: "worker", Definition: definition})
	require.NoError(t, err)
	idle, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Idle", Actor: "worker", Definition: definition})
	require.NoError(t, err)
	observe := func(runUID, status string, revision int64) db.CronRunView {
		t.Helper()
		out, err := s.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: runUID, JobUID: &ran.UID, DefinitionEventUID: &ran.DefinitionEventUID, Actor: "worker", Status: status, Summary: cron.Summary{Version: 1}, ExpectedRevision: revision})
		require.NoError(t, err)
		return out.Run
	}
	older, err := uid.New()
	require.NoError(t, err)
	newer, err := uid.New()
	require.NoError(t, err)
	first := observe(older, "running", 0)
	latest := observe(newer, "failed", 0)
	observe(older, "succeeded", first.Revision)

	read, err := s.CronJobControlRead(ctx, project.ID, ran.UID)
	require.NoError(t, err)
	require.NotNil(t, read.LastRun)
	require.Equal(t, latest.UID, read.LastRun.UID)
	require.Equal(t, "failed", read.LastRun.Status)
	require.Equal(t, "Ran", *read.LastRun.JobName)
	never, err := s.CronJobControlRead(ctx, project.ID, idle.UID)
	require.NoError(t, err)
	require.Nil(t, never.LastRun)

	reads, err := s.ListCronJobControlReads(ctx, project.ID, false)
	require.NoError(t, err)
	byUID := map[string]db.CronJobControlRead{}
	for _, value := range reads {
		byUID[value.Job.UID] = value
	}
	require.Len(t, byUID, 2)
	require.Equal(t, read.LastRun, byUID[ran.UID].LastRun)
	require.Nil(t, byUID[idle.UID].LastRun)

	fleetReads, err := s.ListAllCronJobs(ctx, db.CronAllList{ProjectIDs: []int64{project.ID}})
	require.NoError(t, err)
	fleetByUID := map[string]db.CronFleetJob{}
	for _, value := range fleetReads {
		fleetByUID[value.Job.UID] = value
	}
	require.Len(t, fleetByUID, 2)
	require.Equal(t, read.LastRun, fleetByUID[ran.UID].LastRun)
	require.Nil(t, fleetByUID[idle.UID].LastRun)

	// A future run summary on an archived job must not affect active listings.
	_, _, err = s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, UID: ran.UID, ExpectedEventUID: ran.DefinitionEventUID, Name: ran.Name, Actor: "worker", Definition: definition, Deleted: true})
	require.NoError(t, err)
	q := s.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = q.ExecContext(ctx, `UPDATE cron_runs SET summary_json=$1 WHERE uid=$2`, `{"version":1,"future_field":true}`, latest.UID)
	require.NoError(t, err)
	reads, err = s.ListCronJobControlReads(ctx, project.ID, false)
	require.NoError(t, err)
	require.Len(t, reads, 1)
	require.Equal(t, idle.UID, reads[0].Job.UID)
	fleetReads, err = s.ListAllCronJobs(ctx, db.CronAllList{ProjectIDs: []int64{project.ID}})
	require.NoError(t, err)
	require.Len(t, fleetReads, 1)
	require.Equal(t, idle.UID, fleetReads[0].Job.UID)
	_, err = s.ListCronJobControlReads(ctx, project.ID, true)
	require.ErrorIs(t, err, cron.ErrInvalid)
	_, err = s.ListAllCronJobs(ctx, db.CronAllList{ProjectIDs: []int64{project.ID}, IncludeDeleted: true})
	require.ErrorIs(t, err, cron.ErrInvalid)
	_, err = s.CronJobControlRead(ctx, project.ID, ran.UID)
	require.ErrorIs(t, err, cron.ErrInvalid)
	return nil
}
