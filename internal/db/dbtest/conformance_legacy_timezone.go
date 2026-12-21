package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkLegacyTimezoneRecurrence(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "legacy-timezone")
	require.NoError(t, err)
	rec, _, err := store.CreateRecurrence(ctx, db.CreateRecurrenceIn{ProjectID: project.ID, Actor: "scheduler", Rule: "FREQ=DAILY", DTStart: "2026-08-20", Timezone: "UTC", Template: db.RecurrenceTemplate{Title: "Review"}})
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Existing", Author: "scheduler"})
	require.NoError(t, err)
	q := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = q.ExecContext(ctx, `UPDATE recurrences SET timezone=$1 WHERE id=$2`, "EST", rec.ID)
	require.NoError(t, err)
	_, err = q.ExecContext(ctx, `UPDATE issues SET metadata=$1 WHERE id=$2`, `{"timezone":"Japan","scheduled_on":"2026-08-20[EST]"}`, issue.ID)
	require.NoError(t, err)
	title := "Updated"
	_, err = store.PatchRecurrence(ctx, db.PatchRecurrenceIn{RecurrenceID: rec.ID, IfMatchRev: rec.Revision, Actor: "scheduler", Update: db.RecurrenceUpdate{TemplateTitle: &title}})
	require.NoError(t, err)
	_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "scheduler", Patch: map[string]jsontext.Value{"kind": jsontext.Value(`"weekly"`)}})
	require.NoError(t, err)
	occurrence, err := store.MaterializeNext(ctx, rec.ID, "2026-08-20", "scheduler")
	require.NoError(t, err)
	created, err := store.IssueByID(ctx, occurrence.NewIssueID)
	require.NoError(t, err)
	require.Contains(t, string(created.Metadata), `"timezone":"EST"`)
	return nil
}
