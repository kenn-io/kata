package daemon

import (
	"context"
	"encoding/json/v2"
	"path/filepath"
	"testing"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db/sqlitestore"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/fileevidence"
)

func TestFileEvidenceStructuralCheckSurvivesTUIBypass(t *testing.T) {
	err := captureFileEvidence(t.Context(), ServerConfig{}, []db.Evidence{{Type: "external", Account: "reviewed", File: &fileevidence.Reference{Source: "notes", Path: "x"}}})
	require.Error(t, err)
}

func TestOverruleHintPreservesAttachmentEvidence(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "fixture.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Attachment proof", Author: "worker"})
	require.NoError(t, err)
	body := api.CloseActionRequestBody{Reason: "done", Message: "Completed the requested change and retained its attachment proof.", Evidence: []api.Evidence{{Type: api.EvidenceAttachment, AttachmentID: "report-id"}}}
	refusal := api.NewError(409, "open_refutations", "open refutations", "", map[string]any{"refutations": []db.OpenRefutation{{Refutation: "c:example"}}})
	got := closeRefusalHint(t.Context(), store, issue, body, nil, refusal)
	var apiErr *api.APIError
	require.ErrorAs(t, got, &apiErr)
	require.Contains(t, apiErr.Hint, "--evidence 'attachment:report-id'")
}

func TestOverruleHintKeepsRevisionGuard(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "fixture.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Guarded close", Author: "worker"})
	require.NoError(t, err)
	body := api.CloseActionRequestBody{Reason: "done", Message: "Completed the requested change and checked it in the focused suite.", Evidence: []api.Evidence{{Type: api.EvidenceTest, Command: "go test ./example"}}}
	refusal := api.NewError(409, "open_refutations", "open refutations", "", map[string]any{"refutations": []db.OpenRefutation{{Refutation: "c:example"}}})
	for _, tc := range []struct {
		name    string
		ifMatch *int64
		want    string
	}{
		{name: "guarded", ifMatch: new(int64(7)), want: " --if-match 7"},
		{name: "unguarded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var apiErr *api.APIError
			require.ErrorAs(t, closeRefusalHint(t.Context(), store, issue, body, tc.ifMatch, refusal), &apiErr)
			require.Contains(t, apiErr.Hint, "--overrule 'c:example'")
			if tc.want == "" {
				require.NotContains(t, apiErr.Hint, "--if-match")
				return
			}
			require.Contains(t, apiErr.Hint, tc.want)
		})
	}
}

// Legacy replicas retained object-shaped close evidence; readers keep it
// opaque instead of failing every poll that reaches the event.
func TestCloseProjectionKeepsLegacyEvidenceOpaque(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "fixture.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	issueUID := "01M90000000000000000000001"
	event := db.Event{
		Type: "issue.closed", IssueUID: &issueUID, ProjectUID: "project-uid",
		Payload: `{"reason":"done","evidence":{"type":"test"},"verification_warnings":[{"code":"open_refutations","refutations":[{"refutation":"01M90000000000000000000002","target":"01M90000000000000000000003"}]}]}`,
	}
	projected, err := projectCloseEvent(t.Context(), store, &event)
	require.NoError(t, err)
	require.NotNil(t, projected)
	var fields map[string]any
	require.NoError(t, json.Unmarshal([]byte(projected.Payload), &fields))
	require.Equal(t, map[string]any{"type": "test"}, fields["evidence"], "the legacy shape is released verbatim")
	require.Contains(t, fields, "verification_warnings")
	require.Empty(t, closePayloadEvidence(projected.Payload), "an opaque shape cites no claims or files")
}

type commentGraphReadCounter struct {
	db.Storage
	reads int
}

func (c *commentGraphReadCounter) ReadCommentGraph(ctx context.Context, query db.CommentGraphQuery) (db.CommentGraphData, error) {
	c.reads++
	return c.Storage.ReadCommentGraph(ctx, query)
}

// One response projecting many closes reads each project's comments once.
func TestCloseProjectionSharesCommentReadsAcrossCloses(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "fixture.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Claimed work", Author: "worker"})
	require.NoError(t, err)
	claim, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Completion claim"})
	require.NoError(t, err)
	closes := make([]db.Event, 3)
	for i := range closes {
		closes[i] = db.Event{Type: "issue.closed", IssueUID: &issue.UID, ProjectUID: project.UID,
			Payload: `{"reason":"done","evidence":[{"type":"confirmed","comment":"` + claim.UID + `"}]}`}
	}
	for _, tc := range []struct {
		name  string
		ctx   func(context.Context) context.Context
		reads int
	}{
		{name: "per close", ctx: func(ctx context.Context) context.Context { return ctx }, reads: len(closes)},
		{name: "shared", ctx: withCloseProjectionCache, reads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := &commentGraphReadCounter{Storage: store}
			ctx := tc.ctx(t.Context())
			for i := range closes {
				projected, err := projectCloseEvent(ctx, counter, &closes[i])
				require.NoError(t, err)
				require.NotContains(t, projected.Payload, claim.UID, "the citation renders as a display handle")
			}
			require.Equal(t, tc.reads, counter.reads)
		})
	}
}

// A browser snapshot projects its retained closes and the effective close
// through one shared comment read per project.
func TestSnapshotHistorySharesCommentReadsAcrossCloses(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "fixture.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Claimed work", Author: "worker"})
	require.NoError(t, err)
	claim, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Completion claim"})
	require.NoError(t, err)
	history := make([]db.Event, 3)
	for i := range history {
		history[i] = db.Event{Type: "issue.closed", IssueUID: &issue.UID, ProjectUID: project.UID,
			Payload: `{"reason":"done","evidence":[{"type":"confirmed","comment":"` + claim.UID + `"}]}`}
	}
	effective := history[len(history)-1]
	counter := &commentGraphReadCounter{Storage: store}
	_, err = authorizedSnapshotResponse(t.Context(), counter, db.UISnapshotData{History: history}, &effective, normalizedUISnapshotIntent{}, uiPolicy{}, "")
	require.NoError(t, err)
	require.Equal(t, 1, counter.reads)
}
