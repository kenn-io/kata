package daemon

import (
	"encoding/json/jsontext"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/transcript"
)

// auditRenderStore opens a fresh store with two projects (alpha is audited,
// beta is the foreign project) and returns the store ready for cross-project
// close-audit assertions.
func auditRenderStore(t *testing.T) (*sqlitestore.Store, db.Project, db.Project) {
	t.Helper()
	ctx := t.Context()
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	alpha, err := store.CreateProject(ctx, "alpha")
	require.NoError(t, err)
	beta, err := store.CreateProject(ctx, "beta")
	require.NoError(t, err)
	return store, alpha, beta
}

// TestDoAuditCloses_ForeignParentRendersQualified: when an audited project's
// closed child has its parent in another (active) project, the audit row must
// render the parent as "<project>#<short_id>", not the bare short_id. A bare
// suffix is ambiguous across projects and does not round-trip as a --parent
// filter against the audited project.
func TestDoAuditCloses_ForeignParentRendersQualified(t *testing.T) {
	ctx := t.Context()
	store, alpha, beta := auditRenderStore(t)

	parentBeta, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: beta.ID, Title: "foreign parent", Author: "tester",
	})
	require.NoError(t, err)
	childAlpha, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: alpha.ID, Title: "child in alpha", Author: "tester",
	})
	require.NoError(t, err)
	_, err = store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: childAlpha.ID, ToIssueID: parentBeta.ID,
		Type: "parent", Author: "tester",
	})
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, childAlpha.ID, "done", "tester",
		"Closed the cross-project child after verifying the fix.", nil)
	require.NoError(t, err)

	resp, err := doAuditCloses(ctx, ServerConfig{DB: store},
		&api.AuditClosesRequest{ProjectID: alpha.ID})
	require.NoError(t, err)
	require.Len(t, resp.Body.Rows, 1)
	assert.Equal(t, "beta#"+parentBeta.ShortID, resp.Body.Rows[0].Parent,
		"foreign parent must render qualified as project#short_id")
}

// TestDoAuditCloses_SameProjectParentRendersBare: a same-project parent must
// still render as the bare short_id, with no project qualifier.
func TestDoAuditCloses_SameProjectParentRendersBare(t *testing.T) {
	ctx := t.Context()
	store, alpha, _ := auditRenderStore(t)

	parent, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: alpha.ID, Title: "local parent", Author: "tester",
	})
	require.NoError(t, err)
	child, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: alpha.ID, Title: "local child", Author: "tester",
	})
	require.NoError(t, err)
	_, err = store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: child.ID, ToIssueID: parent.ID,
		Type: "parent", Author: "tester",
	})
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, child.ID, "done", "tester",
		"Closed the same-project child after verifying the fix.", nil)
	require.NoError(t, err)

	resp, err := doAuditCloses(ctx, ServerConfig{DB: store},
		&api.AuditClosesRequest{ProjectID: alpha.ID})
	require.NoError(t, err)
	require.Len(t, resp.Body.Rows, 1)
	assert.Equal(t, parent.ShortID, resp.Body.Rows[0].Parent,
		"same-project parent must render as a bare short_id")
}

func TestDoAuditCloses_AttachmentSnapshotRetainsEvidenceAndParent(t *testing.T) {
	ctx := t.Context()
	store, project, _ := auditRenderStore(t)
	parent, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Report delivery", Author: "operator"})
	require.NoError(t, err)
	child, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Deliver final report", Author: "operator"})
	require.NoError(t, err)
	link, err := store.CreateLink(ctx, db.CreateLinkParams{FromIssueID: child.ID, ToIssueID: parent.ID, Type: "parent", Author: "operator"})
	require.NoError(t, err)
	_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: child.ID, Actor: "operator", Patch: map[string]jsontext.Value{"attachment.report": jsontext.Value(`{"name":"report.pdf","media_type":"application/pdf","size":12,"docbank_version":"6f1c2e8a-2222-4222-8222-222222222222"}`)}})
	require.NoError(t, err)
	_, _, changed, err := store.CloseIssueGuarded(ctx, db.CloseIssueParams{IssueID: child.ID, Reason: "done", Actor: "operator", Evidence: []db.Evidence{{Type: "attachment", AttachmentID: "report"}}})
	require.NoError(t, err)
	require.True(t, changed)
	require.NoError(t, store.DeleteLinkByID(ctx, link.ID))
	response, err := doAuditCloses(ctx, ServerConfig{DB: store}, &api.AuditClosesRequest{ProjectID: project.ID})
	require.NoError(t, err)
	require.Len(t, response.Body.Rows, 1)
	row := response.Body.Rows[0]
	assert.Equal(t, []string{"attachment"}, row.EvidenceTypes)
	assert.NotContains(t, row.Flags, "no-evidence")
	assert.Equal(t, parent.UID, row.ParentUID)
	assert.Equal(t, parent.ShortID, row.Parent)
	filtered, err := doAuditCloses(ctx, ServerConfig{DB: store}, &api.AuditClosesRequest{ProjectID: project.ID, NoEvidence: true})
	require.NoError(t, err)
	assert.Empty(t, filtered.Body.Rows)
}

func TestDoAuditCloses_RejectsForeignIssue(t *testing.T) {
	store, alpha, beta := auditRenderStore(t)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: beta.ID, Title: "foreign issue", Author: "tester"})
	require.NoError(t, err)
	for _, ref := range []string{issue.UID, beta.Name + "#" + issue.ShortID} {
		_, err := doAuditCloses(t.Context(), ServerConfig{DB: store}, &api.AuditClosesRequest{ProjectID: alpha.ID, Issue: ref})
		var apiErr *api.APIError
		require.ErrorAs(t, err, &apiErr)
		require.Equal(t, "issue_not_found", apiErr.Code)
	}
}

func TestAuditClosesMalformedTranscriptPreservesEvidence(t *testing.T) {
	events := []db.Event{{
		Type:    "issue.closed",
		Payload: `{"transcript":{"agent":"pi","session_id":{}},"reason":"done","evidence":[{"type":"test"}]}`,
	}}
	rows, err := buildAuditRows(t.Context(), ServerConfig{}, &api.AuditClosesRequest{}, events)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "done", rows[0].Reason)
	assert.Equal(t, []string{"test"}, rows[0].EvidenceTypes)
	assert.Empty(t, rows[0].Flags)
	assert.Nil(t, rows[0].Transcript)
}

func TestDoAuditCloses_IssueWindowIncludesBothBounds(t *testing.T) {
	store, project, _ := auditRenderStore(t)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Window", Author: "tester"})
	require.NoError(t, err)
	_, events, _, err := store.CloseIssueWithEvents(t.Context(), issue.ID, "done", "tester", "Completed the work.", nil)
	require.NoError(t, err)
	require.Len(t, events, 1)
	stamp := events[0].CreatedAt.UTC()
	in := &api.AuditClosesRequest{ProjectID: project.ID, Issue: issue.UID, Since: stamp.Format(auditTimeFmt), Until: stamp.Format(auditTimeFmt)}
	response, err := doAuditCloses(t.Context(), ServerConfig{DB: store}, in)
	require.NoError(t, err)
	require.Len(t, response.Body.Rows, 1)
	in.Since = ""
	in.Until = stamp.Add(-time.Millisecond).Format(auditTimeFmt)
	response, err = doAuditCloses(t.Context(), ServerConfig{DB: store}, in)
	require.NoError(t, err)
	require.Empty(t, response.Body.Rows)
}

func TestScopedAuditRechecksSessionSubjectBeforeRelease(t *testing.T) {
	store, project, _ := auditRenderStore(t)
	root := createScopedAuthIssue(t, store, project.ID, "Root", nil)
	child := createScopedAuthIssue(t, store, project.ID, "Child", &root)
	ctx := db.WithIssueScopeTargets(withScopedAuthorizationTestPrincipal(t, store, project, root))
	_, _, _, err := store.CloseIssueGuarded(t.Context(), db.CloseIssueParams{
		IssueID: child.ID, Actor: "operator", Reason: "done",
		Transcript: &transcript.Transcript{Agent: "pi", SessionID: "session-1"},
	})
	require.NoError(t, err)
	response, err := doAuditCloses(ctx, ServerConfig{DB: store}, &api.AuditClosesRequest{ProjectID: project.ID, Session: "session-1"})
	require.NoError(t, err)
	require.Len(t, response.Body.Rows, 1)

	// A session lookup does not resolve a subject up front. If the child
	// leaves the subtree before response release, its session must stay hidden.
	parent, err := store.ParentOf(t.Context(), child.ID)
	require.NoError(t, err)
	require.NoError(t, store.DeleteLinkByID(t.Context(), parent.ID))
	scope := issueScopeFromContext(ctx)
	require.NotNil(t, scope)
	var apiErr *api.APIError
	require.ErrorAs(t, validateScopedResponse(ctx, store, *scope), &apiErr)
	require.Equal(t, "issue_not_found", apiErr.Code)
}
