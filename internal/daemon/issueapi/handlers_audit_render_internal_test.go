package issueapi

import (
	"encoding/json/jsontext"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testfix"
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

	resp, err := doAuditCloses(ctx, httpd.Config{DB: store},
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

	resp, err := doAuditCloses(ctx, httpd.Config{DB: store},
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
	response, err := doAuditCloses(ctx, httpd.Config{DB: store}, &api.AuditClosesRequest{ProjectID: project.ID})
	require.NoError(t, err)
	require.Len(t, response.Body.Rows, 1)
	row := response.Body.Rows[0]
	assert.Equal(t, []string{"attachment"}, row.EvidenceTypes)
	assert.NotContains(t, row.Flags, "no-evidence")
	assert.Equal(t, parent.UID, row.ParentUID)
	assert.Equal(t, parent.ShortID, row.Parent)
	filtered, err := doAuditCloses(ctx, httpd.Config{DB: store}, &api.AuditClosesRequest{ProjectID: project.ID, NoEvidence: true})
	require.NoError(t, err)
	assert.Empty(t, filtered.Body.Rows)
}

func TestDoAuditCloses_RejectsForeignIssue(t *testing.T) {
	store, alpha, beta := auditRenderStore(t)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: beta.ID, Title: "foreign issue", Author: "tester"})
	require.NoError(t, err)
	for _, ref := range []string{issue.UID, beta.Name + "#" + issue.ShortID} {
		_, err := doAuditCloses(t.Context(), httpd.Config{DB: store}, &api.AuditClosesRequest{ProjectID: alpha.ID, Issue: ref})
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
	rows, err := buildAuditRows(t.Context(), httpd.Config{}, &api.AuditClosesRequest{}, events)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "done", rows[0].Reason)
	assert.Equal(t, []string{"test"}, rows[0].EvidenceTypes)
	assert.Empty(t, rows[0].Flags)
	assert.Nil(t, rows[0].Transcript)

	events[0].Payload = `{"transcript":{"agent":"claude","session_id":"invalid"},"reason":"done"}`
	rows, err = buildAuditRows(t.Context(), httpd.Config{}, &api.AuditClosesRequest{}, events)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Nil(t, rows[0].Transcript)
	assert.Empty(t, selectAuditCloses(&api.AuditClosesRequest{Session: "invalid"}, events))
}

func TestAuditClosesLegacyThrottleWithoutUID(t *testing.T) {
	short := "abc4"
	closes := selectAuditCloses(&api.AuditClosesRequest{}, []db.Event{
		{Type: "close.throttled", IssueShortID: &short, Actor: "tester"},
		{Type: "issue.closed", IssueShortID: &short, Actor: "tester"},
		{Type: "issue.closed", IssueShortID: &short, Actor: "tester"},
	})
	require.Len(t, closes, 2)
	assert.True(t, closes[0].throttled)
	assert.False(t, closes[1].throttled)
}

func TestDoAuditCloses_MovedSubjectKeepsHistoricalProject(t *testing.T) {
	ctx := t.Context()
	store, alpha, beta := auditRenderStore(t)
	local, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: alpha.ID, Title: "Local", Author: "tester", UID: "01H0000000000000000001ABC4",
	})
	require.NoError(t, err)
	moving, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: alpha.ID, Title: "Moving", Author: "tester", UID: "01H0000000000000000002ABC4",
	})
	require.NoError(t, err)
	require.NotEqual(t, local.ShortID, moving.ShortID)
	_, err = store.InsertCloseThrottledEvent(ctx, moving.ID, "tester", db.CloseThrottledPayload{Reason: "duplicate-message"})
	require.NoError(t, err)
	session := &transcript.Transcript{Agent: "pi", SessionID: "session-1"}
	closeIssue := func(issue db.Issue) db.Issue {
		t.Helper()
		closed, _, _, err := store.CloseIssueGuarded(ctx, db.CloseIssueParams{
			IssueID: issue.ID, Actor: "tester", Reason: "done", Transcript: session,
		})
		require.NoError(t, err)
		return closed
	}
	closeIssue(local)
	closeIssue(moving)
	_, _, _, err = store.ReopenIssue(ctx, moving.ID, "tester")
	require.NoError(t, err)
	closed := closeIssue(moving)
	moved, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: moving.ID, FromProjectID: alpha.ID, ToProjectID: beta.ID, IfMatchRev: closed.Revision, Actor: "tester",
	})
	require.NoError(t, err)
	require.Equal(t, local.ShortID, moved.NewShortID)

	cfg := httpd.Config{DB: store}
	response, err := doAuditCloses(ctx, cfg, &api.AuditClosesRequest{ProjectID: alpha.ID, Session: session.SessionID})
	require.NoError(t, err)
	rows := response.Body.Rows
	require.Len(t, rows, 3)
	assert.Equal(t, local.ShortID, rows[0].Issue)
	assert.NotContains(t, rows[0].Flags, "throttled")
	assert.Equal(t, beta.Name+"#"+moved.NewShortID, rows[1].Issue)
	assert.Contains(t, rows[1].Flags, "throttled")
	assert.Equal(t, beta.Name+"#"+moved.NewShortID, rows[2].Issue)
	assert.NotContains(t, rows[2].Flags, "throttled")

	response, err = doAuditCloses(ctx, cfg, &api.AuditClosesRequest{ProjectID: alpha.ID, Issue: moving.ShortID})
	require.NoError(t, err)
	assert.Equal(t, rows[1:], response.Body.Rows)
	response, err = doAuditCloses(ctx, cfg, &api.AuditClosesRequest{ProjectID: beta.ID, Issue: moving.UID})
	require.NoError(t, err)
	require.Len(t, response.Body.Rows, 2)
	assert.Equal(t, moved.NewShortID, response.Body.Rows[0].Issue)
	assert.Equal(t, moved.NewShortID, response.Body.Rows[1].Issue)
	assert.Contains(t, response.Body.Rows[0].Flags, "throttled")
	assert.NotContains(t, response.Body.Rows[1].Flags, "throttled")
	response, err = doAuditCloses(ctx, cfg, &api.AuditClosesRequest{ProjectID: beta.ID, Session: session.SessionID})
	require.NoError(t, err)
	require.Len(t, response.Body.Rows, 3)
	assert.Equal(t, alpha.Name+"#"+local.ShortID, response.Body.Rows[0].Issue)
	destinationOnly := db.WithAuthorizedProjects(ctx, []string{beta.UID})
	response, err = doAuditCloses(destinationOnly, cfg, &api.AuditClosesRequest{ProjectID: beta.ID, Session: session.SessionID})
	require.NoError(t, err)
	assert.Empty(t, response.Body.Rows)
	response, err = doAuditCloses(destinationOnly, cfg, &api.AuditClosesRequest{ProjectID: beta.ID, Issue: moving.UID})
	require.NoError(t, err)
	assert.Empty(t, response.Body.Rows)
	restricted := db.WithAuthorizedProjects(ctx, []string{alpha.UID})
	response, err = doAuditCloses(restricted, cfg, &api.AuditClosesRequest{ProjectID: alpha.ID, Session: session.SessionID})
	require.NoError(t, err)
	require.Len(t, response.Body.Rows, 1)
	assert.Equal(t, local.ShortID, response.Body.Rows[0].Issue)
}

func TestDoAuditCloses_IssueWindowIncludesBothBounds(t *testing.T) {
	h := newAuditHistory(t)
	issue := h.issue(h.alpha, "Window")
	_, events, _, err := h.store.CloseIssueGuarded(t.Context(), db.CloseIssueParams{
		IssueID: issue.ID, Actor: "tester", Reason: "done", Transcript: &transcript.Transcript{Agent: "pi", SessionID: "session-1"},
	})
	require.NoError(t, err)
	require.Len(t, events, 1)
	stamp := events[0].CreatedAt.UTC()
	for _, ref := range []string{"", issue.UID} {
		in := api.AuditClosesRequest{Issue: ref, Session: "session-1", Since: stamp.Format(auditTimeFmt), Until: stamp.Format(auditTimeFmt)}
		require.Len(t, h.audit(in), 1)
		in.Since = ""
		in.Until = stamp.Add(-time.Millisecond).Format(auditTimeFmt)
		require.Empty(t, h.audit(in))
	}
}

func TestDoAuditCloses_RestrictsReleaseChecksToCandidates(t *testing.T) {
	h := newAuditHistory(t)
	store, project := h.store, h.alpha
	issue := h.issue(project, "Selected")
	other := h.issue(project, "Unrelated close")
	h.issue(project, "Never closed")
	for _, subject := range []db.Issue{issue, other} {
		_, _, _, err := store.CloseIssueGuarded(t.Context(), db.CloseIssueParams{
			IssueID: subject.ID, Actor: "tester", Reason: "done",
			Transcript: &transcript.Transcript{Agent: "pi", SessionID: subject.ShortID},
		})
		require.NoError(t, err)
	}
	restricted := db.WithAuthorizedProjects(t.Context(), []string{project.UID})
	for _, ref := range []string{"", issue.UID} {
		ctx := db.WithExposedIssues(restricted)
		response, err := doAuditCloses(ctx, httpd.Config{DB: store}, &api.AuditClosesRequest{
			ProjectID: project.ID, Issue: ref, Session: issue.ShortID, Since: "2020-01-01T00:00:00Z",
		})
		require.NoError(t, err)
		require.Len(t, response.Body.Rows, 1)
		want := []int64{issue.ID}
		if ref == "" {
			want = append(want, other.ID)
		}
		assert.ElementsMatch(t, want, db.ExposedIssues(ctx))
	}
}

func TestScopedAuditRechecksSessionSubjectBeforeRelease(t *testing.T) {
	h := newAuditHistory(t)
	store, project := h.store, h.alpha
	root := h.issue(project, "Root")
	child := h.childOf(root, "Child")
	ctx := db.WithIssueScopeTargets(httpd.WithPrincipal(t.Context(), httpd.PrincipalFromAPIToken(testfix.CreateScopedToken(t, store, project, root))))
	_, events, _, err := store.CloseIssueGuarded(t.Context(), db.CloseIssueParams{
		IssueID: child.ID, Actor: "operator", Reason: "done",
		Transcript: &transcript.Transcript{Agent: "pi", SessionID: "session-1"},
	})
	require.NoError(t, err)
	// Pulled events have only the issue UID. Only audit resolves that UID.
	_, err = store.ExecContext(t.Context(), "UPDATE events SET issue_id = NULL WHERE id = ?", events[0].ID)
	require.NoError(t, err)
	digest, err := doDigest(ctx, httpd.Config{DB: store}, project.ID, "2020-01-01T00:00:00Z", "", []string{"operator"})
	require.NoError(t, err)
	assert.Zero(t, digest.Body.EventCount)
	response, err := doAuditCloses(ctx, httpd.Config{DB: store}, &api.AuditClosesRequest{ProjectID: project.ID, Session: "session-1"})
	require.NoError(t, err)
	require.Len(t, response.Body.Rows, 1)

	// A session lookup does not resolve a subject up front. If the child
	// leaves the subtree before response release, its session must stay hidden.
	parent, err := store.ParentOf(t.Context(), child.ID)
	require.NoError(t, err)
	require.NoError(t, store.DeleteLinkByID(t.Context(), parent.ID))
	scope := httpd.IssueScopeFromContext(ctx)
	require.NotNil(t, scope)
	targets := db.IssueScopeTargets(ctx)
	require.Contains(t, targets, child.ID)
	allowed, err := store.IssueInScope(ctx, *scope, targets...)
	require.NoError(t, err)
	require.False(t, allowed)
}
