package jsonl_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/jsonl"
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
	for rec, err := range dst.ExportFederationResetImportMappings(ctx, db.ExportFilter{}) {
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
