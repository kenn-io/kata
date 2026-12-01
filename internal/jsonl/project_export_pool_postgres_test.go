package jsonl_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/jsonl"
)

func TestExportProjectScopedPostgresCompletesWithSingleConnection(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)

	cfg := pgstore.DefaultConfig()
	cfg.MaxOpenConns = 1
	store, err := pgstore.OpenWithConfig(ctx, dsn, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	project, err := store.CreateProject(ctx, "single-conn-export")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "Single connection export issue",
		Author:    "user-a",
	})
	require.NoError(t, err)

	exportCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var buf bytes.Buffer
	require.NoError(t, jsonl.Export(exportCtx, store, &buf, jsonl.ExportOptions{ProjectID: project.ID}))
	assert.Contains(t, buf.String(), project.UID)
	assert.Contains(t, buf.String(), issue.UID)

	missingCtx, missingCancel := context.WithTimeout(ctx, 5*time.Second)
	defer missingCancel()
	var missingBuf bytes.Buffer
	err = jsonl.Export(missingCtx, store, &missingBuf, jsonl.ExportOptions{ProjectID: project.ID + 9999})
	require.ErrorIs(t, err, db.ErrNotFound)

	systemProject, err := store.SystemProject(ctx)
	require.NoError(t, err)
	systemCtx, systemCancel := context.WithTimeout(ctx, 5*time.Second)
	defer systemCancel()
	var systemBuf bytes.Buffer
	err = jsonl.Export(systemCtx, store, &systemBuf, jsonl.ExportOptions{ProjectID: systemProject.ID})
	require.ErrorIs(t, err, db.ErrNotFound)
}
