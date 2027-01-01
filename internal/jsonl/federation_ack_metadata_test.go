package jsonl

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestFederationAcknowledgmentMetadataProjectExport(t *testing.T) {
	ctx := t.Context()
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "source.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	selected, err := store.CreateProject(ctx, "selected-project")
	require.NoError(t, err)
	other, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	var keys []string
	// Only the selected project's own marks travel with it. They keep a skipped
	// or already accepted change from being sent again after a restore.
	var selectedMark string
	for _, project := range []db.Project{selected, other} {
		issue, event, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "issue", Author: "worker"})
		require.NoError(t, err)
		require.NotEmpty(t, issue.UID)
		key := db.FederationAcknowledgedEventPrefix + project.UID + "." + event.UID
		query := `INSERT INTO meta(key,value) VALUES(?,?)`
		_, err = store.ExecContext(ctx, query, key, "1")
		require.NoError(t, err)
		keys = append(keys, key)
		if project.ID == selected.ID {
			selectedMark = key
		}
		fence := db.FederationLeaveFencePrefix + project.UID
		_, err = store.ExecContext(ctx, query, fence, "{}")
		require.NoError(t, err)
		keys = append(keys, fence)
		localMove := db.PrivateIssuePrefix + issue.UID
		_, err = store.ExecContext(ctx, query, localMove, "{}")
		require.NoError(t, err)
		keys = append(keys, localMove)
		recurrence := db.FederationRecurrenceMetadataPrefix + project.UID + "." + issue.UID
		_, err = store.ExecContext(ctx, query, recurrence, "1")
		require.NoError(t, err)
		keys = append(keys, recurrence)
		importMapping := db.FederationImportMappingMetadataPrefix + project.UID + ".deadbeef"
		_, err = store.ExecContext(ctx, query, importMapping, "{}")
		require.NoError(t, err)
		keys = append(keys, importMapping)
		importMappingPending := db.FederationImportMappingPendingPrefix + project.UID
		_, err = store.ExecContext(ctx, query, importMappingPending, "1")
		require.NoError(t, err)
		keys = append(keys, importMappingPending)
		importMappingMove := db.FederationImportMappingMovePrefix + project.UID + ".deadbeef"
		_, err = store.ExecContext(ctx, query, importMappingMove, "{}")
		require.NoError(t, err)
		keys = append(keys, importMappingMove)
		importMappingMovePending := db.FederationImportMappingMovePendingPrefix + project.UID + "." + other.UID
		_, err = store.ExecContext(ctx, query, importMappingMovePending, "1")
		require.NoError(t, err)
		keys = append(keys, importMappingMovePending)
		importMappingMoveAny := db.FederationImportMappingMoveAnyPrefix + project.UID
		_, err = store.ExecContext(ctx, query, importMappingMoveAny, "1")
		require.NoError(t, err)
		keys = append(keys, importMappingMoveAny)
	}
	for _, cutover := range []bool{false, true} {
		name := "storage"
		if cutover {
			name = "cutover"
		}
		t.Run(name, func(t *testing.T) {
			var scoped, full bytes.Buffer
			var err error
			if cutover {
				err = exportForCutover(ctx, store, &scoped, ExportOptions{ProjectID: selected.ID})
			} else {
				err = Export(ctx, store, &scoped, ExportOptions{ProjectID: selected.ID})
			}
			require.NoError(t, err)
			if cutover {
				err = exportForCutover(ctx, store, &full, ExportOptions{})
			} else {
				err = Export(ctx, store, &full, ExportOptions{})
			}
			require.NoError(t, err)
			for _, key := range keys {
				if key == selectedMark {
					require.Contains(t, scoped.String(), key)
				} else {
					require.NotContains(t, scoped.String(), key)
				}
				require.Contains(t, full.String(), key)
			}
			single, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "single.db"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = single.Close() })
			require.NoError(t, Import(ctx, bytes.NewReader(scoped.Bytes()), single))
			restoredProject, err := single.ProjectByUID(ctx, selected.UID)
			require.NoError(t, err)
			pending, err := single.PendingFederationPushEvents(ctx, restoredProject.ID, single.InstanceUID(), 0, 10)
			require.NoError(t, err)
			require.Empty(t, pending)
			restored, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "restored.db"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = restored.Close() })
			require.NoError(t, Import(ctx, bytes.NewReader(full.Bytes()), restored))
			var restoredKeys []string
			for record, err := range restored.ExportMeta(ctx) {
				require.NoError(t, err)
				restoredKeys = append(restoredKeys, record.Key)
			}
			for _, key := range keys {
				require.Contains(t, restoredKeys, key)
			}
		})
	}
}
