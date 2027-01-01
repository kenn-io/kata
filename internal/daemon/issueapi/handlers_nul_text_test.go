package issueapi_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestNULTextIs400AndChangesNothing(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	projectID := daemontest.MakeProject(t, env, "github.com/test/nul-text", "nul-text")
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projectID, Title: "Build fails", Author: "tester", Labels: []string{"log"}})
	require.NoError(t, err)
	comment, _, err := env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "first"})
	require.NoError(t, err)
	before, err := env.DB.MaxEventID(ctx)
	require.NoError(t, err)

	project := daemontest.ProjectPath(projectID)
	issuePath := daemontest.IssueURLRef(projectID, issue.ShortID, "")
	const text = "cut\x00off"
	for _, tc := range []struct {
		name, method, path string
		body               any
		names              string
	}{
		{"create body", http.MethodPost, project + "/issues", map[string]any{"actor": "tester", "title": "New", "body": text}, "/body"},
		{"create metadata", http.MethodPost, project + "/issues", map[string]any{"actor": "tester", "title": "New", "metadata": map[string]any{"example.note": text}}, "/metadata/example.note"},
		{"edit body", http.MethodPatch, issuePath, map[string]any{"actor": "tester", "body": text}, "/body"},
		{"comment", http.MethodPost, issuePath + "/comments", map[string]any{"actor": "tester", "body": text}, "/body"},
		{"comment edit", http.MethodPatch, issuePath + "/comments/" + comment.UID, map[string]any{"actor": "tester", "body": text}, "/body"},
		{"close message", http.MethodPost, issuePath + "/actions/close", map[string]any{"actor": "tester", "reason": "done", "message": "Rewrote the parser and checked the whole log " + text}, "/message"},
		{"metadata key", http.MethodPost, issuePath + "/metadata", map[string]any{"actor": "tester", "patch": map[string]any{"example.a\x00b": "x"}}, "/patch/"},
		{"actor in the URL", http.MethodDelete, issuePath + "/labels/log?actor=tester%00", nil, "URL"},
		{"search", http.MethodGet, project + "/search?q=cut%00off", nil, "q"},
		{"search all", http.MethodGet, "/api/v1/search?mode=lexical&sort=oldest&q=cut%00off", nil, "q"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := daemontest.EnvDoRaw(t, env, tc.method, tc.path, tc.body, nil)
			envelope := daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
			assert.Contains(t, envelope.Error.Message, "NUL character")
			assert.Contains(t, envelope.Error.Message, tc.names)
		})
	}
	after, err := env.DB.MaxEventID(ctx)
	require.NoError(t, err)
	assert.Equal(t, before, after, "a refused request must not record an event")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, issuePath+"/comments",
		map[string]any{"actor": "tester", "body": `the escape \u0000 as text`}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
}
