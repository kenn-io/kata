package dbtest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// An operator closes evidence under their own attribution while retaining the
// starter's immutable run identity. Failure paths leave both row and log intact.
func checkCronRunReap(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	job, _ := nativeFederationDefinitions(t, store, p)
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
	return nil
}
