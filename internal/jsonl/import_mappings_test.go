package jsonl_test

import (
	"bytes"
	"encoding/json/jsontext"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/jsonl"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

func TestExportImport_DeletedIssueOmitsImportMappings(t *testing.T) {
	ctx := t.Context()
	src := openExportTestDB(t)
	p, err := src.CreateProject(ctx, "kata")
	require.NoError(t, err)
	live, _, err := src.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "live issue", Author: "tester"})
	require.NoError(t, err)
	deleted, _, err := src.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "deleted issue", Author: "tester", Labels: []string{"deleted-label"}})
	require.NoError(t, err)
	comment, _, err := src.CreateComment(ctx, db.CreateCommentParams{IssueID: deleted.ID, Author: "tester", Body: "deleted comment"})
	require.NoError(t, err)
	link, _, err := src.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: deleted.ID,
		ToIssueID:   live.ID,
		Type:        "blocks",
		Author:      "tester",
	}, db.LinkEventParams{
		EventType:    "issue.linked",
		EventIssueID: deleted.ID,
		FromShortID:  deleted.ShortID, FromUID: deleted.UID,
		ToShortID: live.ShortID, ToUID: live.UID,
		Actor: "tester",
	})
	require.NoError(t, err)
	label := "deleted-label"

	for _, params := range []db.ImportMappingParams{
		{Source: "beads", ExternalID: "live-issue", ObjectType: "issue", ProjectID: p.ID, IssueID: &live.ID},
		{Source: "beads", ExternalID: "deleted-issue", ObjectType: "issue", ProjectID: p.ID, IssueID: &deleted.ID},
		{Source: "beads", ExternalID: "deleted-comment", ObjectType: "comment", ProjectID: p.ID, IssueID: &deleted.ID, CommentID: &comment.ID},
		{Source: "beads", ExternalID: "deleted-label", ObjectType: "label", ProjectID: p.ID, IssueID: &deleted.ID, Label: &label},
		{Source: "beads", ExternalID: "deleted-link", ObjectType: "link", ProjectID: p.ID, IssueID: &deleted.ID, LinkID: &link.ID},
	} {
		_, err := src.UpsertImportMapping(ctx, params)
		require.NoError(t, err)
	}
	_, _, _, err = src.SoftDeleteIssue(ctx, deleted.ID, "tester", "")
	require.NoError(t, err)

	var buf bytes.Buffer
	require.NoError(t, jsonl.Export(ctx, src, &buf, jsonl.ExportOptions{IncludeDeleted: false}))
	exported := buf.String()
	assert.Contains(t, exported, `"external_id":"live-issue"`)
	assert.NotContains(t, exported, `"external_id":"deleted-issue"`)
	assert.NotContains(t, exported, `"external_id":"deleted-comment"`)
	assert.NotContains(t, exported, `"external_id":"deleted-label"`)
	assert.NotContains(t, exported, `"external_id":"deleted-link"`)

	dst := openExportTestDB(t)
	require.NoError(t, jsonl.Import(ctx, bytes.NewReader(buf.Bytes()), dst))

	got, err := dst.ImportMappingsByProjectSource(ctx, p.ID, "beads")
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "live-issue", got[0].ExternalID)
}

func TestExportImport_PreservesImportMappings(t *testing.T) {
	ctx := t.Context()
	src := openExportTestDB(t)
	p, err := src.CreateProject(ctx, "kata")
	require.NoError(t, err)
	issue, _, err := src.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "from beads", Author: "tester"})
	require.NoError(t, err)
	comment, _, err := src.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "comment"})
	require.NoError(t, err)
	srcUpdated := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)

	_, err = src.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source:          "beads",
		ExternalID:      "issue-1",
		ObjectType:      "issue",
		ProjectID:       p.ID,
		IssueID:         &issue.ID,
		SourceUpdatedAt: &srcUpdated,
		SourceSnapshot:  &db.SourceSnapshot{Assignee: new(string)},
	})
	require.NoError(t, err)
	_, err = src.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source:     "beads",
		ExternalID: "comment-1",
		ObjectType: "comment",
		ProjectID:  p.ID,
		IssueID:    &issue.ID,
		CommentID:  &comment.ID,
	})
	require.NoError(t, err)

	var buf bytes.Buffer
	require.NoError(t, jsonl.Export(ctx, src, &buf, jsonl.ExportOptions{IncludeDeleted: true}))
	assert.Contains(t, buf.String(), `"kind":"import_mapping"`)

	dst := openExportTestDB(t)
	require.NoError(t, jsonl.Import(ctx, bytes.NewReader(buf.Bytes()), dst))

	got, err := dst.ImportMappingsByProjectSource(ctx, p.ID, "beads")
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "issue-1", got[0].ExternalID)
	assert.Equal(t, "comment-1", got[1].ExternalID)
	require.Equal(t, &db.SourceSnapshot{Assignee: new(string)}, got[0].SourceSnapshot)
	require.Nil(t, got[1].SourceSnapshot)
	require.NotNil(t, got[0].SourceUpdatedAt)
	assert.True(t, got[0].SourceUpdatedAt.Equal(srcUpdated), "got %s, want %s", got[0].SourceUpdatedAt, srcUpdated)
}

func TestExportImport_PreservesMidResetImportMappings(t *testing.T) {
	ctx := t.Context()
	src := openExportTestDB(t)
	p, err := src.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	issue, _, err := src.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "from beads", Author: "tester"})
	require.NoError(t, err)
	_, err = src.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source:     "beads",
		ExternalID: "bd-mid-reset",
		ObjectType: "issue",
		ProjectID:  p.ID,
		IssueID:    &issue.ID,
	})
	require.NoError(t, err)
	_, err = src.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 7, HubProjectUID: p.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, src.ResetFederatedProject(ctx, p.ID, 2, 1))

	var fullBuf bytes.Buffer
	require.NoError(t, jsonl.Export(ctx, src, &fullBuf, jsonl.ExportOptions{IncludeDeleted: true}))
	require.Contains(t, fullBuf.String(), `"kind":"federation_reset_import_mapping"`)
	require.Contains(t, fullBuf.String(), `"external_id":"bd-mid-reset"`)

	var projectBuf bytes.Buffer
	require.NoError(t, jsonl.Export(ctx, src, &projectBuf, jsonl.ExportOptions{ProjectID: p.ID, IncludeDeleted: true}))
	require.NotContains(t, projectBuf.String(), `"kind":"federation_reset_import_mapping"`)

	dst := openExportTestDB(t)
	require.NoError(t, jsonl.Import(ctx, bytes.NewReader(fullBuf.Bytes()), dst))
	var saved int
	for rec, err := range dst.ExportFederationResetImportMappings(ctx, db.ExportFilter{IncludeDeleted: true}) {
		require.NoError(t, err)
		require.Equal(t, "bd-mid-reset", rec.ExternalID)
		saved++
	}
	require.Equal(t, 1, saved)
	// Overlapping import must remain blocked on the restored mid-reset DB.
	_, _, err = dst.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: p.ID, Source: "beads", Actor: "tester",
		Items: []db.ImportItem{{ExternalID: "bd-mid-reset", Title: "duplicate?"}},
	})
	require.ErrorIs(t, err, db.ErrImportValidation)

	// Merge-project import must reject federation_reset_import_mapping records.
	mergeDst := openExportTestDB(t)
	err = jsonl.ImportWithOptions(ctx, bytes.NewReader(fullBuf.Bytes()), mergeDst, jsonl.ImportOptions{MergeProject: true})
	require.Error(t, err)
}

func openDualBackendStores(t *testing.T, backend, schemaPrefix string) (db.Storage, db.Storage) {
	t.Helper()
	if backend == "sqlite" {
		src, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "source.db"))
		require.NoError(t, err)
		dst, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "target.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = src.Close(); _ = dst.Close() })
		return src, dst
	}
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	dsn, cleanup := pgenv.NewPostgresContainer(t, t.Context())
	t.Cleanup(cleanup)
	src, err := pgstore.OpenWithConfig(t.Context(), dsn, pgstore.Config{Schema: schemaPrefix + "_source", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	dst, err := pgstore.OpenWithConfig(t.Context(), dsn, pgstore.Config{Schema: schemaPrefix + "_target", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = src.Close(); _ = dst.Close() })
	return src, dst
}

func TestExport_RefusesFilteredExportDuringFederationReset(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			src, _ := openDualBackendStores(t, backend, "reset_filter")
			p, err := src.CreateProject(ctx, "spoke-project")
			require.NoError(t, err)
			deleted, _, err := src.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: p.ID, Title: "deleted task", Body: "deleted body", Author: "tester",
			})
			require.NoError(t, err)
			snapTitle := "deleted-original-title"
			snapBody := "deleted-original-body"
			_, err = src.UpsertImportMapping(ctx, db.ImportMappingParams{
				Source:         "beads",
				ExternalID:     "bd-deleted-mid-reset",
				ObjectType:     "issue",
				ProjectID:      p.ID,
				IssueID:        &deleted.ID,
				SourceSnapshot: &db.SourceSnapshot{Title: &snapTitle, Body: &snapBody},
			})
			require.NoError(t, err)
			_, _, _, err = src.SoftDeleteIssue(ctx, deleted.ID, "tester", "")
			require.NoError(t, err)
			_, err = src.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
				HubProjectID: 7, HubProjectUID: p.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true,
			})
			require.NoError(t, err)
			require.NoError(t, src.ResetFederatedProject(ctx, p.ID, 2, 1))

			var filtered bytes.Buffer
			err = jsonl.Export(ctx, src, &filtered, jsonl.ExportOptions{IncludeDeleted: false})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "federation reset replay")
			assert.Contains(t, err.Error(), "--include-deleted")
			assert.NotContains(t, filtered.String(), snapTitle)
			assert.NotContains(t, filtered.String(), snapBody)

			// Once baseline replay finishes, filtered exports succeed again.
			binding, err := src.FederationBindingByProject(ctx, p.ID)
			require.NoError(t, err)
			require.NoError(t, src.AdvanceFederationPullCursor(
				db.WithFederationBaselineComplete(ctx, db.FederationBaselineCompletion{
					ReplayHorizonEventID: binding.ReplayHorizonEventID,
					ReplayGeneration:     binding.ReplayGeneration,
					ExpectedCursor:       10,
				}),
				p.ID, 10,
			))
			var after bytes.Buffer
			require.NoError(t, jsonl.Export(ctx, src, &after, jsonl.ExportOptions{IncludeDeleted: false}))
			assert.NotContains(t, after.String(), snapTitle)
			assert.NotContains(t, after.String(), snapBody)
		})
	}
}

func TestImportAsStandalone_ResolvesMidResetImportMappings(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			src, dst := openDualBackendStores(t, backend, "reset_standalone")
			p, err := src.CreateProject(ctx, "spoke-project")
			require.NoError(t, err)
			kept, keptEv, err := src.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: p.ID, Title: "kept task", Body: "kept body", Author: "tester",
			})
			require.NoError(t, err)
			peer, peerEv, err := src.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: p.ID, Title: "peer task", Author: "tester",
			})
			require.NoError(t, err)
			missing, _, err := src.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: p.ID, Title: "missing task", Author: "tester",
			})
			require.NoError(t, err)

			keptComment, keptCommentEv, err := src.CreateComment(ctx, db.CreateCommentParams{
				IssueID: kept.ID, Author: "tester", Body: "kept comment",
			})
			require.NoError(t, err)
			_, keptLabelEv, err := src.AddLabelAndEvent(ctx, kept.ID, db.LabelEventParams{
				EventType: "issue.labeled", Label: "kept-label", Actor: "tester",
			})
			require.NoError(t, err)
			keptLink, keptLinkEv, err := src.CreateLinkAndEvent(ctx, db.CreateLinkParams{
				FromIssueID: kept.ID, ToIssueID: peer.ID, Type: "blocks", Author: "tester",
			}, db.LinkEventParams{
				EventType:    "issue.linked",
				EventIssueID: kept.ID,
				FromShortID:  kept.ShortID, FromUID: kept.UID,
				ToShortID: peer.ShortID, ToUID: peer.UID,
				Actor: "tester",
			})
			require.NoError(t, err)
			missingComment, _, err := src.CreateComment(ctx, db.CreateCommentParams{
				IssueID: missing.ID, Author: "tester", Body: "missing comment",
			})
			require.NoError(t, err)
			_, err = src.AddLabel(ctx, missing.ID, "missing-label", "tester")
			require.NoError(t, err)
			missingLink, _, err := src.CreateLinkAndEvent(ctx, db.CreateLinkParams{
				FromIssueID: missing.ID, ToIssueID: kept.ID, Type: "blocks", Author: "tester",
			}, db.LinkEventParams{
				EventType:    "issue.linked",
				EventIssueID: missing.ID,
				FromShortID:  missing.ShortID, FromUID: missing.UID,
				ToShortID: kept.ShortID, ToUID: kept.UID,
				Actor: "tester",
			})
			require.NoError(t, err)

			keptTitle := "kept task"
			keptBody := "kept body"
			keptLabel := "kept-label"
			missingLabel := "missing-label"
			for _, params := range []db.ImportMappingParams{
				{Source: "beads", ExternalID: "bd-kept", ObjectType: "issue", ProjectID: p.ID, IssueID: &kept.ID, SourceSnapshot: &db.SourceSnapshot{Title: &keptTitle, Body: &keptBody}},
				{Source: "beads", ExternalID: "bd-kept-comment", ObjectType: "comment", ProjectID: p.ID, IssueID: &kept.ID, CommentID: &keptComment.ID},
				{Source: "beads", ExternalID: "bd-kept-label", ObjectType: "label", ProjectID: p.ID, IssueID: &kept.ID, Label: &keptLabel},
				{Source: "beads", ExternalID: "bd-kept-link", ObjectType: "link", ProjectID: p.ID, IssueID: &kept.ID, LinkID: &keptLink.ID},
				{Source: "beads", ExternalID: "bd-peer", ObjectType: "issue", ProjectID: p.ID, IssueID: &peer.ID},
				{Source: "beads", ExternalID: "bd-missing", ObjectType: "issue", ProjectID: p.ID, IssueID: &missing.ID},
				{Source: "beads", ExternalID: "bd-missing-comment", ObjectType: "comment", ProjectID: p.ID, IssueID: &missing.ID, CommentID: &missingComment.ID},
				{Source: "beads", ExternalID: "bd-missing-label", ObjectType: "label", ProjectID: p.ID, IssueID: &missing.ID, Label: &missingLabel},
				{Source: "beads", ExternalID: "bd-missing-link", ObjectType: "link", ProjectID: p.ID, IssueID: &missing.ID, LinkID: &missingLink.ID},
			} {
				_, err := src.UpsertImportMapping(ctx, params)
				require.NoError(t, err)
			}

			_, err = src.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
				HubProjectID: 7, HubProjectUID: p.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true,
			})
			require.NoError(t, err)
			require.NoError(t, src.ResetFederatedProject(ctx, p.ID, 2, 1))

			// Partially replay only kept, peer, and kept's comment/label/link so
			// missing remains absent while federation_reset_import_mappings still
			// holds every saved row.
			for _, ev := range []db.Event{keptEv, peerEv, keptCommentEv, keptLabelEv, keptLinkEv} {
				_, err = src.InsertRemoteEvent(ctx, p.ID, db.RemoteEvent{
					EventUID:          ev.UID,
					OriginInstanceUID: ev.OriginInstanceUID,
					ProjectUID:        ev.ProjectUID,
					ProjectName:       ev.ProjectName,
					IssueUID:          ev.IssueUID,
					RelatedIssueUID:   ev.RelatedIssueUID,
					Type:              ev.Type,
					Actor:             ev.Actor,
					HLCPhysicalMS:     ev.HLCPhysicalMS,
					HLCCounter:        ev.HLCCounter,
					ContentHash:       ev.ContentHash,
					Payload:           jsontext.Value(ev.Payload),
					CreatedAt:         ev.CreatedAt,
				})
				require.NoError(t, err)
			}
			require.NoError(t, src.MaterializeFederatedProject(ctx, p.ID))

			var fullBuf bytes.Buffer
			require.NoError(t, jsonl.Export(ctx, src, &fullBuf, jsonl.ExportOptions{IncludeDeleted: true}))
			require.Contains(t, fullBuf.String(), `"kind":"federation_reset_import_mapping"`)

			require.NoError(t, jsonl.ImportWithOptions(ctx, bytes.NewReader(fullBuf.Bytes()), dst, jsonl.ImportOptions{AsStandalone: true}))

			// No pending reset mappings may remain after detaching as standalone.
			var remaining int
			for _, err := range dst.ExportFederationResetImportMappings(ctx, db.ExportFilter{IncludeDeleted: true}) {
				require.NoError(t, err)
				remaining++
			}
			assert.Zero(t, remaining)

			// Surviving targets are resolved into live import_mappings; absent ones are discarded.
			got, err := dst.ImportMappingsByProjectSource(ctx, p.ID, "beads")
			require.NoError(t, err)
			gotByExt := make(map[string]db.ImportMapping, len(got))
			gotExtIDs := make([]string, 0, len(got))
			for _, m := range got {
				gotByExt[m.ExternalID] = m
				gotExtIDs = append(gotExtIDs, m.ExternalID)
			}
			assert.ElementsMatch(t, []string{
				"bd-kept", "bd-kept-comment", "bd-kept-label", "bd-kept-link", "bd-peer",
			}, gotExtIDs)
			require.NotNil(t, gotByExt["bd-kept"].SourceSnapshot)
			assert.Equal(t, &keptTitle, gotByExt["bd-kept"].SourceSnapshot.Title)
			assert.Equal(t, &keptBody, gotByExt["bd-kept"].SourceSnapshot.Body)
			assert.NotNil(t, gotByExt["bd-kept-comment"].CommentID)
			assert.Equal(t, &keptLabel, gotByExt["bd-kept-label"].Label)
			assert.NotNil(t, gotByExt["bd-kept-link"].LinkID)

			// Subsequent imports must succeed without reset-blocking or duplicating kept.
			importNow := time.Now().UTC()
			res, _, err := dst.ImportBatch(ctx, db.ImportBatchParams{
				ProjectID: p.ID,
				Source:    "beads",
				Actor:     "tester",
				Items: []db.ImportItem{
					{ExternalID: "bd-kept", Title: "kept task updated", Status: "open", Author: "tester", CreatedAt: importNow, UpdatedAt: importNow},
					{ExternalID: "bd-brand-new", Title: "brand new task", Status: "open", Author: "tester", CreatedAt: importNow, UpdatedAt: importNow},
				},
			})
			require.NoError(t, err)
			assert.Equal(t, 1, res.Created)
			assert.Equal(t, 1, res.Updated)
			updatedKept, err := dst.IssueByUID(ctx, kept.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			assert.Equal(t, "kept task updated", updatedKept.Title)
		})
	}
}
