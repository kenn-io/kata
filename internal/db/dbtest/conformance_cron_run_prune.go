package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/uid"
)

// ObserveAgedCronRun creates real observation evidence, then moves its run time
// into the past in both projection and source payload before any peer reads it.
func ObserveAgedCronRun(t *testing.T, store db.Storage, project db.Project, job db.CronJob, actor string, at time.Time) db.CronRun {
	t.Helper()
	return observeAgedRun(t, store, project, &job.UID, &job.DefinitionEventUID, nil, nil, actor, "succeeded", at, at)
}

func observeAgedRun(t *testing.T, store db.Storage, project db.Project, jobUID, jobDefUID, workflowUID, workflowDefUID *string, actor, status string, createdAt, updatedAt time.Time) db.CronRun {
	t.Helper()
	id, err := uid.New()
	require.NoError(t, err)
	obs := db.ObserveCronRun{
		ProjectID:                  project.ID,
		UID:                        id,
		Actor:                      actor,
		JobUID:                     jobUID,
		DefinitionEventUID:         jobDefUID,
		WorkflowUID:                workflowUID,
		WorkflowDefinitionEventUID: workflowDefUID,
		Status:                     status,
		Summary:                    cron.Summary{Version: 1},
	}
	if status == "skipped" {
		end := createdAt
		obs.EndedAt = &end
	}
	observed, err := store.ObserveCronRun(t.Context(), obs)
	require.NoError(t, err)
	run := observed.Run.CronRun
	run.CreatedAt, run.UpdatedAt = createdAt, updatedAt
	payload, err := json.Marshal(db.NewCronRunObservation(run, project.UID))
	require.NoError(t, err)
	q := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = q.ExecContext(t.Context(), `UPDATE cron_runs SET created_at=$1,updated_at=$2 WHERE uid=$3`,
		createdAt.UTC().Format(db.CronRunCreatedAtFormat), updatedAt.UTC().Format(time.RFC3339Nano), id)
	require.NoError(t, err)
	for _, event := range observed.Events {
		if event.Type != "cron.run.observed" {
			continue
		}
		hash, err := db.EventContentHash(db.EventHashInput{
			UID:               event.UID,
			OriginInstanceUID: event.OriginInstanceUID,
			ProjectUID:        project.UID,
			Type:              event.Type,
			Actor:             event.Actor,
			HLCPhysicalMS:     event.HLCPhysicalMS,
			HLCCounter:        event.HLCCounter,
			CreatedAt:         event.CreatedAt.UTC().Format(db.EventTimestampFormat),
			Payload:           payload,
		})
		require.NoError(t, err)
		_, err = q.ExecContext(t.Context(), `UPDATE events SET payload=$1,content_hash=$2 WHERE id=$3`, string(payload), hash, event.ID)
		require.NoError(t, err)
	}
	return run
}

// Contract: pruning removes only old terminal evidence beyond each definition's
// newest kept set, returns exact pruned/retained counts, deletes matching run
// events, and records a project stream reset only on nonempty commits.
func checkCronRunPrune(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "prune-project")
	require.NoError(t, err)
	wfDef, err := cron.ParseWorkflow([]byte(`{"version":1,"steps":[{"key":"check","kind":"command","command":"true"}]}`))
	require.NoError(t, err)
	wf, _, err := store.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, Name: "Nightly", Actor: "operator", Definition: wfDef})
	require.NoError(t, err)
	wfOld, _, err := store.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, Name: "Legacy", Actor: "operator", Definition: wfDef})
	require.NoError(t, err)
	jobDef, err := cron.ParseJob([]byte(`{"version":1,"kind":"job","trigger":{"kind":"manual"},"action":{"kind":"execute","workflow_uid":"` + wf.UID + `"},"issue":{"kind":"per-run","title":"Run"},"overlap":"forbid","catchup":"skip"}`))
	require.NoError(t, err)
	job, _, err := store.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Daily", Actor: "operator", Definition: jobDef})
	require.NoError(t, err)

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cutoff := base.Add(10 * 24 * time.Hour)

	// Earlier runs where job ran wfOld (3 runs): job's newest 2 are much later,
	// so wfOld's own partition must still protect old2 and old3 while pruning old1.
	old1 := observeAgedRun(t, store, project, &job.UID, &job.DefinitionEventUID, &wfOld.UID, &wfOld.DefinitionEventUID, "operator", "succeeded", base.Add(1*time.Hour), base.Add(1*time.Hour))
	old2 := observeAgedRun(t, store, project, &job.UID, &job.DefinitionEventUID, &wfOld.UID, &wfOld.DefinitionEventUID, "operator", "succeeded", base.Add(2*time.Hour), base.Add(2*time.Hour))
	old3 := observeAgedRun(t, store, project, &job.UID, &job.DefinitionEventUID, &wfOld.UID, &wfOld.DefinitionEventUID, "operator", "succeeded", base.Add(3*time.Hour), base.Add(3*time.Hour))

	// Job runs on wf: 7 total
	// - old succeeded (day 1) -> eligible
	// - old skipped (day 2) -> eligible
	// - old failed (day 3) -> eligible
	// - old running (day 4) -> never eligible
	// - old created (day 5) but updated after cutoff -> outside both keep=2 sets; survives ONLY via updated_at guard
	// - old terminal (day 6) -> kept by job keep=2 (along with day 11)
	// - newest succeeded (day 11) -> kept by job and wf keep=2
	j1 := observeAgedRun(t, store, project, &job.UID, &job.DefinitionEventUID, &wf.UID, &wf.DefinitionEventUID, "operator", "succeeded", base.Add(1*24*time.Hour), base.Add(1*24*time.Hour))
	j2 := observeAgedRun(t, store, project, &job.UID, &job.DefinitionEventUID, &wf.UID, &wf.DefinitionEventUID, "operator", "skipped", base.Add(2*24*time.Hour), base.Add(2*24*time.Hour))
	j3 := observeAgedRun(t, store, project, &job.UID, &job.DefinitionEventUID, &wf.UID, &wf.DefinitionEventUID, "operator", "failed", base.Add(3*24*time.Hour), base.Add(3*24*time.Hour))
	jRunning := observeAgedRun(t, store, project, &job.UID, &job.DefinitionEventUID, &wf.UID, &wf.DefinitionEventUID, "operator", "running", base.Add(4*24*time.Hour), base.Add(4*24*time.Hour))
	jRecentUpdate := observeAgedRun(t, store, project, &job.UID, &job.DefinitionEventUID, &wf.UID, &wf.DefinitionEventUID, "operator", "cancelled", base.Add(5*24*time.Hour), cutoff.Add(time.Hour))
	jKeptOld := observeAgedRun(t, store, project, &job.UID, &job.DefinitionEventUID, &wf.UID, &wf.DefinitionEventUID, "operator", "succeeded", base.Add(6*24*time.Hour), base.Add(6*24*time.Hour))
	jNewest := observeAgedRun(t, store, project, &job.UID, &job.DefinitionEventUID, &wf.UID, &wf.DefinitionEventUID, "operator", "succeeded", cutoff.Add(24*time.Hour), cutoff.Add(24*time.Hour))

	// Workflow-only runs on wf: w1 (day 0.5, eligible) and w2 (day 7, kept in wf's top 2 with jNewest).
	w1 := observeAgedRun(t, store, project, nil, nil, &wf.UID, &wf.DefinitionEventUID, "operator", "unknown", base.Add(12*time.Hour), base.Add(12*time.Hour))
	w2 := observeAgedRun(t, store, project, nil, nil, &wf.UID, &wf.DefinitionEventUID, "operator", "succeeded", base.Add(7*24*time.Hour), base.Add(7*24*time.Hour))

	// Invalid parameters fail closed.
	for _, bad := range []db.PruneCronRuns{
		{ProjectID: project.ID, Actor: "operator", Keep: 1, Limit: 1},
		{ProjectID: project.ID, Actor: "operator", Before: cutoff, Keep: 1001, Limit: 1},
		{ProjectID: project.ID, Actor: "operator", Before: cutoff, Keep: 1, Limit: 20001},
		{ProjectID: project.ID, Actor: "operator", Before: cutoff, Keep: 1, Limit: 1, JobUID: job.UID, WorkflowUID: wf.UID},
		{ProjectID: project.ID, Actor: "", Before: cutoff, Keep: 1, Limit: 1},
	} {
		_, err := store.PruneCronRuns(ctx, bad)
		require.ErrorIs(t, err, cron.ErrInvalid)
	}

	// Preview with limit=2 selects old1 (hour 1) and w1 (hour 12) without mutating state.
	preview, err := store.PruneCronRuns(ctx, db.PruneCronRuns{
		ProjectID: project.ID, Actor: "operator", Before: cutoff, Keep: 2, Limit: 2, DryRun: true,
	})
	require.NoError(t, err)
	require.True(t, preview.DryRun)
	require.Equal(t, 2, preview.Pruned)
	require.Equal(t, 10, preview.Retained)
	require.Equal(t, 2, preview.EventsDeleted)
	require.True(t, preview.More)
	require.False(t, preview.ReplicasWillRebuild)
	require.Nil(t, preview.AuditEvent)
	require.Zero(t, preview.ResetAfterEventID)
	require.Len(t, preview.Groups, 2)
	require.NotNil(t, preview.Groups[0].JobUID)
	require.Equal(t, job.UID, *preview.Groups[0].JobUID)
	require.Equal(t, "Daily", preview.Groups[0].Name)
	require.Equal(t, 1, preview.Groups[0].Pruned)
	require.Equal(t, 9, preview.Groups[0].Retained)
	require.Equal(t, 1, preview.Groups[0].Counts["succeeded"])
	require.NotNil(t, preview.Groups[1].WorkflowUID)
	require.Equal(t, wf.UID, *preview.Groups[1].WorkflowUID)
	require.Equal(t, "Nightly", preview.Groups[1].Name)
	require.Equal(t, 1, preview.Groups[1].Pruned)
	require.Equal(t, 1, preview.Groups[1].Retained)
	require.Equal(t, 1, preview.Groups[1].Counts["unknown"])

	auditEvents, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Types: []string{"project.cron_runs_pruned"}, Limit: 10})
	require.NoError(t, err)
	require.Empty(t, auditEvents, "preview must not append an audit event")

	runsBeforeCommit, err := store.ListCronRuns(ctx, db.CronRunList{ProjectID: project.ID, Limit: 20})
	require.NoError(t, err)
	require.Len(t, runsBeforeCommit, 12)

	// Commit batch 1 (limit=2): deletes old1 and w1, appends an audit event, and records a reset cursor.
	batch1, err := store.PruneCronRuns(ctx, db.PruneCronRuns{
		ProjectID: project.ID, Actor: "operator", Before: cutoff, Keep: 2, Limit: 2, DryRun: false,
	})
	require.NoError(t, err)
	require.False(t, batch1.DryRun)
	require.Equal(t, 2, batch1.Pruned)
	require.Equal(t, 10, batch1.Retained)
	require.Equal(t, 2, batch1.EventsDeleted)
	require.True(t, batch1.More)
	require.True(t, batch1.ReplicasWillRebuild)
	require.NotNil(t, batch1.AuditEvent)
	require.Equal(t, "project.cron_runs_pruned", batch1.AuditEvent.Type)
	require.Equal(t, "operator", batch1.AuditEvent.Actor)
	require.Greater(t, batch1.ResetAfterEventID, batch1.AuditEvent.ID)

	uiCursor, err := store.(db.UIStore).UIEventCursor(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, uiCursor, batch1.ResetAfterEventID)

	_, err = store.CronRun(ctx, project.ID, old1.UID)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.CronRun(ctx, project.ID, w1.UID)
	require.ErrorIs(t, err, db.ErrNotFound)

	// Commit batch 2 filtered by job_uid: deletes j1 (succeeded), j2 (skipped), j3 (failed),
	// while keeping old2/old3 (wfOld's newest 2), jKeptOld/jNewest (job's newest 2),
	// jRunning (running), and jRecentUpdate (updated after cutoff).
	batch2, err := store.PruneCronRuns(ctx, db.PruneCronRuns{
		ProjectID: project.ID, Actor: "operator", Before: cutoff, Keep: 2, Limit: 10, JobUID: job.UID, DryRun: false,
	})
	require.NoError(t, err)
	require.Equal(t, 3, batch2.Pruned)
	require.Equal(t, 6, batch2.Retained)
	require.False(t, batch2.More)
	require.True(t, batch2.ReplicasWillRebuild)
	require.NotNil(t, batch2.AuditEvent)
	require.Greater(t, batch2.ResetAfterEventID, batch1.ResetAfterEventID)
	require.Len(t, batch2.Groups, 1)
	require.Equal(t, 1, batch2.Groups[0].Counts["succeeded"])
	require.Equal(t, 1, batch2.Groups[0].Counts["skipped"])
	require.Equal(t, 1, batch2.Groups[0].Counts["failed"])
	require.Equal(t, 6, batch2.Groups[0].Retained)

	// Empty retry changes nothing and records no new reset or audit event.
	empty, err := store.PruneCronRuns(ctx, db.PruneCronRuns{
		ProjectID: project.ID, Actor: "operator", Before: cutoff, Keep: 2, Limit: 10, DryRun: false,
	})
	require.NoError(t, err)
	require.Zero(t, empty.Pruned)
	require.Equal(t, 7, empty.Retained)
	require.Zero(t, empty.EventsDeleted)
	require.False(t, empty.ReplicasWillRebuild)
	require.Nil(t, empty.AuditEvent)
	require.Zero(t, empty.ResetAfterEventID)
	require.Empty(t, empty.Groups)

	// Exactly two immutable audit events were appended, carrying actor, settings, and counts.
	auditEvents, err = store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Types: []string{"project.cron_runs_pruned"}, Limit: 10})
	require.NoError(t, err)
	require.Len(t, auditEvents, 2)
	var batch2Audit struct {
		Before        time.Time `json:"before"`
		Keep          int       `json:"keep"`
		Limit         int       `json:"limit"`
		JobUID        string    `json:"job_uid"`
		Pruned        int       `json:"pruned"`
		Retained      int       `json:"retained"`
		EventsDeleted int       `json:"events_deleted"`
		More          bool      `json:"more"`
	}
	require.NoError(t, json.Unmarshal([]byte(auditEvents[1].Payload), &batch2Audit))
	require.Equal(t, "operator", auditEvents[1].Actor)
	require.True(t, batch2Audit.Before.Equal(cutoff))
	require.Equal(t, 2, batch2Audit.Keep)
	require.Equal(t, 10, batch2Audit.Limit)
	require.Equal(t, job.UID, batch2Audit.JobUID)
	require.Equal(t, 3, batch2Audit.Pruned)
	require.Equal(t, 6, batch2Audit.Retained)
	require.Equal(t, 3, batch2Audit.EventsDeleted)
	require.False(t, batch2Audit.More)

	// Retained runs remain intact: old2, old3, jRunning, jRecentUpdate, jKeptOld, jNewest, w2.
	remaining, err := store.ListCronRuns(ctx, db.CronRunList{ProjectID: project.ID, Limit: 20})
	require.NoError(t, err)
	gotUIDs := make([]string, 0, len(remaining))
	for _, r := range remaining {
		gotUIDs = append(gotUIDs, r.UID)
	}
	require.ElementsMatch(t, []string{old2.UID, old3.UID, jRunning.UID, jRecentUpdate.UID, jKeptOld.UID, jNewest.UID, w2.UID}, gotUIDs)
	// Pruned runs j1/j2/j3 are gone.
	_, err = store.CronRun(ctx, project.ID, j1.UID)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.CronRun(ctx, project.ID, j2.UID)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.CronRun(ctx, project.ID, j3.UID)
	require.ErrorIs(t, err, db.ErrNotFound)
	return nil
}

// Contract: pending relay deliveries and prepared resets block pruning; once
// drained, a committed prune invalidates relay enrollments (both with and
// without an existing checkpoint) and replicas refuse pruning.
func checkCronPruneRelayReset(t *testing.T, store db.Storage, backend Backend) error {
	ctx := t.Context()
	fixture := NewRelayLinkBoundaryFixture(t, store, "prune-root")
	def, err := cron.ParseJob([]byte(`{"version":1,"kind":"job","trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"Review"},"issue":{"kind":"per-run","title":"Review"},"overlap":"forbid","catchup":"skip"}`))
	require.NoError(t, err)
	job, _, err := store.PutCronJob(ctx, db.PutCronJob{ProjectID: fixture.Project.ID, Name: "Review", Actor: "operator", Definition: def})
	require.NoError(t, err)
	for i := range 2 {
		ObserveAgedCronRun(t, store, fixture.Project, job, "operator", time.Date(2026, 1, i+1, 0, 0, 0, 0, time.UTC))
	}
	cutoff := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)

	replica := backend.Open(t)
	t.Cleanup(func() { _ = replica.Close() })
	otherPeer, err := uid.New()
	require.NoError(t, err)

	// Enrollment 0 gets a checkpoint installed; enrollment 1 never gets one.
	grant0, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{
		ProjectID: fixture.Project.ID, ParentTokenID: fixture.ParentTokenID,
		SpokeInstanceUID: replica.InstanceUID(), ProtocolVersion: db.RelayProtocolVersion, ServeDownstream: true,
	})
	require.NoError(t, err)
	_, err = store.PruneCronRuns(ctx, db.PruneCronRuns{ProjectID: fixture.Project.ID, Actor: "operator", Before: cutoff, Keep: 1, DryRun: true})
	require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush)

	DrainRelayGrant(t, store, grant0.Enrollment.RelayBindingUID, grant0.Enrollment.RelayResetEpoch)
	initial, err := store.(feddb.RelayResetStore).CreateRelayReset(ctx, grant0.Enrollment.RelayBindingUID, fixture.Signer)
	require.NoError(t, err)
	// Prepared reset blocks pruning until activated.
	_, err = store.PruneCronRuns(ctx, db.PruneCronRuns{ProjectID: fixture.Project.ID, Actor: "operator", Before: cutoff, Keep: 1})
	require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush)
	_, err = store.PendingRelayDeliveries(feddb.WithRelayRequestedEpoch(ctx, initial.Translation.Authority.Epoch), grant0.Enrollment.RelayBindingUID, db.RelayStreamEvent, 100)
	require.NoError(t, err)
	DrainRelayGrant(t, store, grant0.Enrollment.RelayBindingUID, initial.Translation.Authority.Epoch)

	// Install replica and verify replica refuses pruning.
	replicaProject, err := replica.CreateProjectWithUID(ctx, "replica-project", fixture.Project.UID)
	require.NoError(t, err)
	pin, err := store.RootAuthority(ctx, fixture.Project.UID)
	require.NoError(t, err)
	require.NoError(t, replica.PinRootAuthority(ctx, pin))
	_, err = replica.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: replicaProject.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example",
		HubProjectID: fixture.Project.ID, HubProjectUID: fixture.Project.UID, Actor: "relay-member", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	_, err = replica.SetRelayBindingConfig(ctx, replicaProject.ID, db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion, BindingUID: grant0.Enrollment.RelayBindingUID,
		AuthorityUID: pin.AuthorityUID, UpstreamInstanceUID: store.InstanceUID(),
		HubPath: []string{pin.AuthorityUID, replica.InstanceUID()}, LocalActor: "relay-member", ServeDownstream: true, ResetEpoch: 1,
	})
	require.NoError(t, err)
	require.NoError(t, replica.(feddb.RelayResetStore).InstallRelayReset(ctx, grant0.Enrollment.RelayBindingUID, initial.Manifest, initial.Snapshot, initial.Translation))

	_, err = replica.PruneCronRuns(ctx, db.PruneCronRuns{ProjectID: replicaProject.ID, Actor: "operator", Before: cutoff, Keep: 1, DryRun: true})
	require.ErrorIs(t, err, db.ErrFederatedSpokeUnsupported)

	// Disabling federation on a replica must not transfer pruning authority.
	_, err = replica.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: replicaProject.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example",
		HubProjectID: fixture.Project.ID, HubProjectUID: fixture.Project.UID, Actor: "relay-member", Enabled: false,
	})
	require.NoError(t, err)
	_, err = replica.PruneCronRuns(ctx, db.PruneCronRuns{ProjectID: replicaProject.ID, Actor: "operator", Before: cutoff, Keep: 1, DryRun: true})
	require.ErrorIs(t, err, db.ErrFederatedSpokeUnsupported)
	_, err = replica.PruneCronRuns(ctx, db.PruneCronRuns{ProjectID: replicaProject.ID, Actor: "operator", Before: cutoff, Keep: 1, DryRun: false})
	require.ErrorIs(t, err, db.ErrFederatedSpokeUnsupported)

	// Enrollment 1 without a checkpoint.
	grant1, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{
		ProjectID: fixture.Project.ID, ParentTokenID: fixture.ParentTokenID,
		SpokeInstanceUID: otherPeer, ProtocolVersion: db.RelayProtocolVersion,
	})
	require.NoError(t, err)
	DrainRelayGrant(t, store, grant1.Enrollment.RelayBindingUID, grant1.Enrollment.RelayResetEpoch)

	bootstrap := store.(feddb.RelayResetBootstrapStore)
	needs0, err := bootstrap.RelayEnrollmentNeedsReset(ctx, grant0.Enrollment.RelayBindingUID)
	require.NoError(t, err)
	require.False(t, needs0)
	needs1, err := bootstrap.RelayEnrollmentNeedsReset(ctx, grant1.Enrollment.RelayBindingUID)
	require.NoError(t, err)
	require.False(t, needs1)

	// Committed prune forces both enrollments to rebuild.
	pruned, err := store.PruneCronRuns(ctx, db.PruneCronRuns{ProjectID: fixture.Project.ID, Actor: "operator", Before: cutoff, Keep: 1})
	require.NoError(t, err)
	require.Equal(t, 1, pruned.Pruned)
	require.Equal(t, 1, pruned.Retained)
	require.Positive(t, pruned.ResetAfterEventID)

	needs0, err = bootstrap.RelayEnrollmentNeedsReset(ctx, grant0.Enrollment.RelayBindingUID)
	require.NoError(t, err)
	require.True(t, needs0)
	needs1, err = bootstrap.RelayEnrollmentNeedsReset(ctx, grant1.Enrollment.RelayBindingUID)
	require.NoError(t, err)
	require.True(t, needs1)
	return nil
}
