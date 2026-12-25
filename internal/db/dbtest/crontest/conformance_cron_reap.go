package crontest

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/uid"
)

// An operator closes evidence under their own attribution while retaining the
// starter's immutable run identity. Failure paths leave both row and log intact.
func checkCronRunReap(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	job, _ := dbtest.NativeFederationDefinitions(t, store, p)
	id, err := uid.New()
	require.NoError(t, err)
	start := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	in := db.ObserveCronRun{ProjectID: p.ID, UID: id, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "starter", Teammate: new("runner"), ExecutorLabel: new("runtime-a"), Status: "running", StartedAt: &start, Summary: cron.Summary{Version: 1, Message: "Previous progress", InputTokens: 23, OutputTokens: 7}}
	observed, err := store.ObserveCronRun(ctx, in)
	require.NoError(t, err)
	request := db.ReapCronRun{ProjectID: p.ID, UID: id, Actor: "operator", ExpectedRevision: observed.Run.Revision, Now: observed.Run.UpdatedAt.Add(24 * time.Hour)}
	foreign, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	before, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	wrong := request
	wrong.ExpectedRevision++
	_, err = store.ReapCronRun(ctx, wrong)
	require.ErrorIs(t, err, db.ErrCronConflict)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = store.ReapCronRun(cancelled, request)
	require.ErrorIs(t, err, context.Canceled)
	early := request
	early.Now = observed.Run.UpdatedAt
	_, err = store.ReapCronRun(ctx, early)
	require.ErrorIs(t, err, db.ErrCronRunNotStale)
	wrong = request
	wrong.ProjectID = foreign.ID
	_, err = store.ReapCronRun(ctx, wrong)
	require.ErrorIs(t, err, db.ErrNotFound)
	current, err := store.CronRun(ctx, p.ID, id)
	require.NoError(t, err)
	require.Equal(t, observed.Run, current)
	after, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	// Rejected reap operations add no events.
	require.Equal(t, before, after)
	reaped, err := store.ReapCronRun(ctx, request)
	require.NoError(t, err)
	require.Len(t, reaped.Events, 1)
	require.Equal(t, "operator", reaped.Events[0].Actor)
	require.Equal(t, "cron.run.observed", reaped.Events[0].Type)
	require.Equal(t, "unknown", reaped.Run.Status)
	require.Equal(t, "starter", reaped.Run.Actor)
	require.Equal(t, observed.Run.Revision+1, reaped.Run.Revision)
	require.Equal(t, request.Now.UTC(), reaped.Run.UpdatedAt)
	require.Equal(t, observed.Run.Summary, reaped.Run.Summary)
	unchanged := reaped.Run
	unchanged.Status = observed.Run.Status
	unchanged.Summary.Message = observed.Run.Summary.Message
	unchanged.Revision = observed.Run.Revision
	unchanged.UpdatedAt = observed.Run.UpdatedAt
	require.Equal(t, observed.Run, unchanged)
	_, err = store.ReapCronRun(ctx, request)
	require.ErrorIs(t, err, db.ErrCronConflict, "an operator retry cannot emit another event")
	request.ExpectedRevision = reaped.Run.Revision
	request.Force = true
	_, err = store.ReapCronRun(ctx, request)
	require.ErrorIs(t, err, db.ErrCronRunNotRunning)
	// Late truth must refresh the revision after the operator's write.
	in.Status = "succeeded"
	in.ExpectedRevision = observed.Run.Revision
	_, err = store.ObserveCronRun(ctx, in)
	require.ErrorIs(t, err, db.ErrCronConflict)
	in.ExpectedRevision = reaped.Run.Revision
	_, err = store.ObserveCronRun(ctx, in)
	require.NoError(t, err)

	// An undecodable stored job definition refuses non-forced reap without
	// writing events, while an explicit forced reap still succeeds.
	unreadableJob, _, err := store.PutCronJob(ctx, db.PutCronJob{
		ProjectID: p.ID, Name: "Future job", Actor: "starter", Definition: job.Definition,
	})
	require.NoError(t, err)
	unreadableRunID, err := uid.New()
	require.NoError(t, err)
	unreadableObserved, err := store.ObserveCronRun(ctx, db.ObserveCronRun{
		ProjectID: p.ID, UID: unreadableRunID, JobUID: &unreadableJob.UID, DefinitionEventUID: &unreadableJob.DefinitionEventUID,
		Actor: "starter", Status: "running", Summary: cron.Summary{Version: 1},
	})
	require.NoError(t, err)
	q := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = q.ExecContext(ctx, `UPDATE cron_jobs SET definition_json=$1 WHERE uid=$2`, `{"version":1,"unexpected":true}`, unreadableJob.UID)
	require.NoError(t, err)
	beforeUnevaluated, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	unreadableReq := db.ReapCronRun{
		ProjectID: p.ID, UID: unreadableRunID, Actor: "operator",
		ExpectedRevision: unreadableObserved.Run.Revision, Now: unreadableObserved.Run.UpdatedAt.Add(25 * time.Hour),
	}
	_, err = store.ReapCronRun(ctx, unreadableReq)
	require.ErrorIs(t, err, db.ErrCronRunUnevaluated)
	afterUnevaluated, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, beforeUnevaluated, afterUnevaluated)
	unreadableReq.Force = true
	forcedReap, err := store.ReapCronRun(ctx, unreadableReq)
	require.NoError(t, err)
	require.Equal(t, "unknown", forcedReap.Run.Status)
	require.Len(t, forcedReap.Events, 1)
	require.Equal(t, "operator", forcedReap.Events[0].Actor)
	return nil
}

// Restored evidence can retain sub-millisecond precision, including at the
// exact stale deadline reported to an operator.
func checkCronRunReapRestoredDeadline(t *testing.T, source db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()
	project, err := source.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	job, _ := dbtest.NativeFederationDefinitions(t, source, project)
	id, err := uid.New()
	require.NoError(t, err)
	observed, err := source.ObserveCronRun(ctx, db.ObserveCronRun{
		ProjectID: project.ID, UID: id, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID,
		Actor: "starter", Status: "running", Summary: cron.Summary{Version: 1},
	})
	require.NoError(t, err)
	records, err := dbtest.CollectImportRecords(ctx, source, db.ExportFilter{IncludeDeleted: true})
	require.NoError(t, err)
	evidenceTime := observed.Run.UpdatedAt.Add(500 * time.Microsecond)
	found := false
	for _, record := range records {
		if run, ok := record.(*db.CronRunExport); ok && run.UID == id {
			run.UpdatedAt = evidenceTime
			found = true
		}
	}
	require.True(t, found)
	restored := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, restored.Close()) })
	require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
	target, err := restored.ProjectByUID(ctx, project.UID)
	require.NoError(t, err)
	run, err := restored.CronRun(ctx, target.ID, id)
	require.NoError(t, err)
	require.Equal(t, evidenceTime, run.UpdatedAt)
	staleness := cron.Staleness(run.Status, run.UpdatedAt, job.Definition.TimeoutSeconds, evidenceTime)
	if staleness == nil {
		t.Fatal("running cron run has no staleness deadline")
	}
	deadline := staleness.StaleAt
	atDeadline := cron.Staleness(run.Status, run.UpdatedAt, job.Definition.TimeoutSeconds, deadline)
	if atDeadline == nil {
		t.Fatal("running cron run has no staleness at its deadline")
	}
	require.True(t, atDeadline.Stale)
	reaped, err := restored.ReapCronRun(ctx, db.ReapCronRun{
		ProjectID: target.ID, UID: id, Actor: "operator", ExpectedRevision: run.Revision, Now: deadline,
	})
	require.NoError(t, err)
	require.Equal(t, "unknown", reaped.Run.Status)
	require.Equal(t, deadline.UTC().Truncate(time.Millisecond), reaped.Run.UpdatedAt)
	require.Len(t, reaped.Events, 1)
	return nil
}

// Reaping runs with retained session references or structured v2 summaries on
// a spoke requires matching federation admission, even when Force is set, and
// refuses commits when the binding changes before commit.
func checkCronRunReapFeatureAdmission(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "reap-admission-project")
	require.NoError(t, err)
	job, _ := dbtest.NativeFederationDefinitions(t, store, p)
	cases := []struct {
		name     string
		summary  cron.Summary
		wantSess bool
		wantV2   bool
	}{
		{
			name:     "sessions only",
			summary:  cron.Summary{Version: 1, Sessions: &[]cron.Session{{Agent: "codex", SessionID: "00000000-0000-4000-8000-000000000001"}}},
			wantSess: true,
		},
		{
			name:    "summary v2 only",
			summary: cron.Summary{Version: 1, Reason: "agent_quota"},
			wantV2:  true,
		},
		{
			name:     "sessions and summary v2",
			summary:  cron.Summary{Version: 1, Reason: "agent_quota", Sessions: &[]cron.Session{{Agent: "codex", SessionID: "00000000-0000-4000-8000-000000000002"}}},
			wantSess: true,
			wantV2:   true,
		},
	}
	runs := make([]db.CronRunView, len(cases))
	for i, tc := range cases {
		id, err := uid.New()
		require.NoError(t, err)
		obs, err := store.ObserveCronRun(ctx, db.ObserveCronRun{
			ProjectID: p.ID, UID: id, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID,
			Actor: "starter", Status: "running", Summary: tc.summary,
		})
		require.NoError(t, err)
		runs[i] = obs.Run
	}
	binding, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example",
		HubProjectID: 1, HubProjectUID: p.UID, Actor: "operator", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	changed := binding
	changed.HubProjectID++

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := runs[i]
			before, err := store.MaxEventID(ctx)
			require.NoError(t, err)
			req := db.ReapCronRun{
				ProjectID: p.ID, UID: run.UID, Actor: "operator",
				ExpectedRevision: run.Revision, Force: true, Now: run.UpdatedAt.Add(time.Minute),
			}
			_, err = store.ReapCronRun(ctx, req)
			admitErr, ok := errors.AsType[*db.CronRunAdmissionRequiredError](err)
			require.True(t, ok, "expected CronRunAdmissionRequiredError, got %v", err)
			require.Equal(t, tc.wantSess, admitErr.Sessions)
			require.Equal(t, tc.wantV2, admitErr.SummaryV2)

			// Stale binding fence must fail closed without mutating run or events.
			staleCtx := ctx
			if tc.wantSess {
				staleCtx = db.WithCronSessionsBinding(staleCtx, &changed)
			}
			if tc.wantV2 {
				staleCtx = db.WithCronSummaryBinding(staleCtx, &changed)
			}
			_, err = store.ReapCronRun(staleCtx, req)
			require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
			after, err := store.MaxEventID(ctx)
			require.NoError(t, err)
			require.Equal(t, before, after)
			current, err := store.CronRun(ctx, p.ID, run.UID)
			require.NoError(t, err)
			require.Equal(t, run, current)

			// Matching binding fence permits the reap and preserves the summary.
			admittedCtx := ctx
			if tc.wantSess {
				admittedCtx = db.WithCronSessionsBinding(admittedCtx, &binding)
			}
			if tc.wantV2 {
				admittedCtx = db.WithCronSummaryBinding(admittedCtx, &binding)
			}
			reaped, err := store.ReapCronRun(admittedCtx, req)
			require.NoError(t, err)
			require.Equal(t, "unknown", reaped.Run.Status)
			require.Equal(t, run.Summary, reaped.Run.Summary)
			require.Equal(t, "starter", reaped.Run.Actor)
			require.Len(t, reaped.Events, 1)
		})
	}
	return nil
}
