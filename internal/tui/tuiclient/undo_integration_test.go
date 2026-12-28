package tuiclient

import (
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// A body save made against the content revision the editor opened at is
// refused once another client has edited the body, writes nothing, and a
// save that names no revision still goes through.
func TestClientEditBodyRefusesStaleContentRevision(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Example", Body: "before", Author: "alice"})
	require.NoError(t, err)
	client := NewClient(env.URL, env.HTTP)

	opened, err := client.GetIssueDetail(ctx, project.ID, issue.UID)
	require.NoError(t, err)
	revision := opened.Issue.ContentRevision

	_, err = client.EditBody(ctx, project.ID, issue.UID, "other client's text", "bob", &revision)
	require.NoError(t, err)

	_, err = client.EditBody(ctx, project.ID, issue.UID, "stale editor's text", "alice", &revision)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, http.StatusPreconditionFailed, apiErr.Status)
	require.Equal(t, "revision_conflict", apiErr.Code)
	current, err := env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "other client's text", current.Body)

	resp, err := client.EditBody(ctx, project.ID, issue.UID, "unguarded text", "alice", nil)
	require.NoError(t, err)
	require.True(t, resp.Changed)
	current, err = env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "unguarded text", current.Body)
}

// Against a daemon older than 0.53.0 the body save carries no
// expected_content_revision (the daemon would reject the unknown field) and
// succeeds as it did before the field existed.
func TestClientEditBodyOmitsContentRevisionForOlderDaemon(t *testing.T) {
	revision := int64(3)
	for _, tc := range []struct {
		version string
		sent    bool
	}{{"0.52.0", false}, {"0.53.0", true}} {
		t.Run(tc.version, func(t *testing.T) {
			var raw map[string]any
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/health" {
					respondJSON(t, w, map[string]any{"ok": true, "api_schema_version": tc.version})
					return
				}
				require.Equal(t, http.MethodPatch, r.Method)
				require.NoError(t, json.UnmarshalRead(r.Body, &raw))
				respondJSON(t, w, map[string]any{"issue": map[string]any{"uid": "u"}, "changed": true})
			})
			resp, err := c.EditBody(t.Context(), 7, "abc4", "new body", "alice", &revision)
			require.NoError(t, err)
			require.True(t, resp.Changed)
			require.Equal(t, "new body", raw["body"])
			_, sent := raw["expected_content_revision"]
			require.Equal(t, tc.sent, sent)
		})
	}
}
