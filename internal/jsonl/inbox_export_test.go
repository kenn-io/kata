package jsonl_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/jsonl"
)

func TestProjectScopedExportAndMergeImportStripLegacyInboxRole(t *testing.T) {
	ctx := t.Context()

	source := openExportTestDB(t)
	legacy, err := source.CreateProject(ctx, "legacy-inbox")
	require.NoError(t, err)
	_, err = source.ExecContext(ctx, `UPDATE projects SET metadata = '{"role":"inbox"}' WHERE id = ?`, legacy.ID)
	require.NoError(t, err)

	// Project-scoped export must omit both inbox_project_uid and legacy role:"inbox".
	var scopedBuf bytes.Buffer
	require.NoError(t, jsonl.Export(ctx, source, &scopedBuf, jsonl.ExportOptions{ProjectID: legacy.ID}))
	require.NotContains(t, scopedBuf.String(), db.MetaKeyInboxProjectUID)
	require.NotContains(t, scopedBuf.String(), `"inbox"`)

	// Merging a pre-upgrade scoped export that still carries legacy role:"inbox"
	// must not set or erase the recipient's local Inbox.
	recipient := openExportTestDB(t)
	existing, err := recipient.CreateProject(ctx, "existing-inbox")
	require.NoError(t, err)
	_, err = recipient.ExecContext(ctx, `UPDATE projects SET metadata = '{"role":"inbox"}' WHERE id = ?`, existing.ID)
	require.NoError(t, err)

	// Re-inject legacy role:"inbox" into the exported project line to simulate an older exporter.
	legacyExport := strings.Replace(scopedBuf.String(), `"metadata":{}`, `"metadata":{"role":"inbox"}`, 1)
	err = jsonl.ImportWithOptions(ctx, strings.NewReader(legacyExport), recipient, jsonl.ImportOptions{MergeProject: true})
	require.NoError(t, err)

	gotExisting, err := recipient.ProjectByID(ctx, existing.ID)
	require.NoError(t, err)
	require.JSONEq(t, `{"role":"inbox"}`, string(gotExisting.Metadata))
	gotImported, err := recipient.ProjectByName(ctx, "legacy-inbox")
	require.NoError(t, err)
	require.JSONEq(t, `{}`, string(gotImported.Metadata))
}
