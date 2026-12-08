package dbtest

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

// Explanations report eligibility without changing progress or the event cursor.
func checkRecurringExplain(t *testing.T, s db.Storage) error {
	ctx := t.Context()
	p, parent, job, progress := recurringFixture(t, s, "all")
	now := progress.Anchor
	check := func(reason string, fails bool) db.RecurringExplanation {
		t.Helper()
		verifyReadOnly := reason == "due" || fails
		readCtx := ctx
		var before int64
		var original db.Issue
		if verifyReadOnly {
			var e error
			before, e = s.MaxEventID(ctx)
			require.NoError(t, e)
			original, e = s.IssueByID(ctx, parent.ID)
			require.NoError(t, e)
			readCtx = db.WithTransactionFence(ctx, func(context.Context, db.Transaction) error { return errors.New("write fence must not run") })
		}
		out, e := s.ExplainRecurringCron(readCtx, p.ID, job.UID, now)
		if fails {
			require.Error(t, e)
		} else {
			require.NoError(t, e)
		}
		require.Equal(t, reason, string(out.Reason))
		require.Equal(t, out.Reason.PublicDetail(), out.Detail)
		if verifyReadOnly {
			after, e := s.MaxEventID(ctx)
			require.NoError(t, e)
			require.Equal(t, before, after)
			current, e := s.IssueByID(ctx, parent.ID)
			require.NoError(t, e)
			require.Equal(t, original.Revision, current.Revision)
			require.Equal(t, original.Metadata, current.Metadata)
		}
		return out
	}
	now = progress.Anchor.Add(4 * time.Hour)
	check("due", false)
	// Project pause and delivery cutoffs gate explanation as they gate dispatch.
	_, e := s.SetCronProjectPause(ctx, db.SetCronProjectPauseIn{ProjectID: p.ID, Actor: "operator", Reason: "maintenance", Paused: true})
	require.NoError(t, e)
	check("project_paused", false)
	_, e = s.SetCronProjectPause(ctx, db.SetCronProjectPauseIn{ProjectID: p.ID, Actor: "operator"})
	require.NoError(t, e)
	q := s.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, e = q.ExecContext(ctx, `UPDATE projects SET metadata=$1 WHERE id=$2`, `{"`+db.CronPassoverMetadataPrefix+job.UID+`":{"version":2}}`, p.ID)
	require.NoError(t, e)
	check("passover_invalid", true)
	cutoff := now.UTC().Format(time.RFC3339Nano)
	_, e = q.ExecContext(ctx, `UPDATE projects SET metadata=$1 WHERE id=$2`, `{"`+db.CronPassoverMetadataPrefix+job.UID+`":{"version":1,"through":"`+cutoff+`","by":"operator"}}`, p.ID)
	require.NoError(t, e)
	check("idle", false)
	_, e = q.ExecContext(ctx, `UPDATE projects SET metadata='{}' WHERE id=$1`, p.ID)
	require.NoError(t, e)
	job.Definition.Catchup = "latest"
	job.Definition.Trigger = cron.Trigger{Kind: "cron", Cron: "* * * * *"}
	job, _, e = s.PutCronJob(ctx, db.PutCronJob{UID: job.UID, ProjectID: p.ID, Name: job.Name, Actor: "operator", ExpectedEventUID: job.DefinitionEventUID, Definition: job.Definition})
	require.NoError(t, e)
	now = progress.Anchor.Add(1501 * time.Minute)
	check("scanning", false)
	adapter, _, e := s.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, Name: "Adapter inspection", Actor: "operator", Definition: cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Inspect"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Inspection"}, Overlap: "forbid", Catchup: "all"}})
	require.NoError(t, e)
	job = adapter
	check("external_adapter", false)
	return nil
}

func checkRecurringExplainArchivedBinding(t *testing.T, s db.Storage) error {
	p, _, job, progress := recurringFixture(t, s, "all")
	_, err := s.EnableProjectFederation(t.Context(), p.ID, "operator")
	require.NoError(t, err)
	_, _, err = s.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: p.ID, Actor: "operator", Force: true})
	require.NoError(t, err)
	q := s.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = q.ExecContext(t.Context(), `UPDATE federation_bindings SET enabled=0 WHERE project_id=$1`, p.ID)
	require.NoError(t, err)
	out, err := s.ExplainRecurringCron(t.Context(), p.ID, job.UID, progress.Anchor)
	require.NoError(t, err)
	require.Equal(t, cron.DispatchProjectUnavailable, out.Reason)
	return nil
}
