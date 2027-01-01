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
	// Only the selected project's own marks, held cursor, and skipped-comment
	// guards travel with it. They keep skipped work from resending, keep held
	// offline tasks across a reset, and keep skipped-comment move guards intact.
	selectedKeys := map[string]bool{}
	var selectedIssue db.Issue
	for _, project := range []db.Project{selected, other} {
		issue, event, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "issue", Author: "worker"})
		require.NoError(t, err)
		require.NotEmpty(t, issue.UID)
		key := db.FederationAcknowledgedEventPrefix + project.UID + "." + event.UID
		query := `INSERT INTO meta(key,value) VALUES(?,?)`
		_, err = store.ExecContext(ctx, query, key, "1")
		require.NoError(t, err)
		keys = append(keys, key)
		heldCursor := db.FederationHeldCursorPrefix + project.UID
		_, err = store.ExecContext(ctx, query, heldCursor, "0")
		require.NoError(t, err)
		keys = append(keys, heldCursor)
		skippedComment := db.FederationSkippedCommentPrefix + issue.UID
		_, err = store.ExecContext(ctx, query, skippedComment, "1")
		require.NoError(t, err)
		keys = append(keys, skippedComment)
		if project.ID == selected.ID {
			selectedIssue = issue
			selectedKeys[key] = true
			selectedKeys[heldCursor] = true
			selectedKeys[skippedComment] = true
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
				if selectedKeys[key] {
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
			dest, err := single.CreateProject(ctx, "destination")
			require.NoError(t, err)
			restoredIssue, err := single.IssueByUID(ctx, selectedIssue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = single.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: restoredIssue.ID, FromProjectID: restoredProject.ID, ToProjectID: dest.ID,
				IfMatchRev: restoredIssue.Revision, Actor: "worker",
			})
			require.ErrorIs(t, err, db.ErrFederatedMoveUnsharedHistory)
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

func TestSingleProjectExportKeepsHeldOfflineTaskAcrossReset(t *testing.T) {
	ctx := t.Context()
	source, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "source.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = source.Close() })
	project, err := source.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	_, err = source.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 1, HubProjectUID: project.UID, Actor: "worker", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	_, sent, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "sent", Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, source.AdvanceFederationPushCursor(ctx, project.ID, sent.ID))
	_, err = source.LeaveFederationReplica(ctx, project.ID)
	require.NoError(t, err)
	offline, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "offline task", Author: "worker"})
	require.NoError(t, err)
	_, err = source.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 1, HubProjectUID: project.UID, Actor: "worker", Enabled: true, PushEnabled: false,
	})
	require.NoError(t, err)

	var scoped bytes.Buffer
	require.NoError(t, Export(ctx, source, &scoped, ExportOptions{ProjectID: project.ID}))
	restored, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "restored.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = restored.Close() })
	require.NoError(t, Import(ctx, bytes.NewReader(scoped.Bytes()), restored))
	restoredProject, err := restored.ProjectByUID(ctx, project.UID)
	require.NoError(t, err)
	require.NoError(t, restored.ResetFederatedProject(ctx, restoredProject.ID, 1, 0))
	got, err := restored.IssueByUID(ctx, offline.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "offline task", got.Title)
}
