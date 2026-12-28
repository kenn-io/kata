package issueapi_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/testenv"
)

func notificationSlots(t *testing.T, env *testenv.Env, issueID int64) map[string]notification.Value {
	t.Helper()
	issue, err := env.DB.IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	var slots map[string]notification.Value
	require.NoError(t, json.Unmarshal([]byte(issue.Metadata), &slots))
	return slots
}

// A reply answers only the request that was sent to that exact teammate about
// that exact comment.
func TestCommentReplyClearsOnlyTheMatchingRequest(t *testing.T) {
	env := testenv.New(t)
	project := daemontest.SeedProject(t, env, "example-project")
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Finding", Author: "coordinator"})
	require.NoError(t, err)
	target, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "coordinator", Body: "Finding"})
	require.NoError(t, err)
	notify := daemontest.IssuePathRef(project.ID, issue.ShortID, "notifications")
	daemontest.EnvPostJSON(t, env, notify, map[string]any{"actor": "coordinator", "to": "reader/review", "re": target.UID, "message": "Inspect this finding"}, nil)
	daemontest.EnvPostJSON(t, env, notify, map[string]any{"actor": "coordinator", "to": "reader", "message": "Keep this human request"}, nil)

	daemontest.EnvPostJSON(t, env, daemontest.IssuePathRef(project.ID, issue.ShortID, "comments"), map[string]any{
		"actor": "reader", "teammate": "review", "body": "I have checked the requested finding.", "reply_to": target.UID, "kind": "reply",
	}, nil)

	slots := notificationSlots(t, env, issue.ID)
	assert.NotContains(t, slots, notification.MetadataKey("reader/review"))
	assert.Equal(t, notification.Value{From: "coordinator", Message: "Keep this human request"}, slots[notification.MetadataKey("reader")])
}

// The requester waits on the issue where they asked. An answer settles the
// request there and tells them there, wherever the comment and the answer are.
func TestTypedAnswerSettlesTheRequestAndNotifiesTheRequester(t *testing.T) {
	for _, kind := range []string{"reply", "confirm", "refute"} {
		for _, layout := range []struct {
			name                              string
			commentElsewhere, answerElsewhere bool
		}{{name: "same issue"}, {name: "answer elsewhere", answerElsewhere: true}, {name: "comment and answer elsewhere", commentElsewhere: true, answerElsewhere: true}} {
			t.Run(kind+"/"+layout.name, func(t *testing.T) {
				env := testenv.New(t)
				project := daemontest.SeedProject(t, env, "example-project")
				asked, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Finding", Author: "coordinator"})
				require.NoError(t, err)
				other, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Follow-up", Author: "worker"})
				require.NoError(t, err)
				commentIssue, answerIssue := asked, asked
				if layout.commentElsewhere {
					commentIssue = other
				}
				if layout.answerElsewhere {
					answerIssue = other
				}
				target, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: commentIssue.ID, Author: "reviewer", Body: "Finding"})
				require.NoError(t, err)
				daemontest.EnvPostJSON(t, env, daemontest.IssuePathRef(project.ID, asked.ShortID, "notifications"), map[string]any{
					"actor": "coordinator", "to": "worker", "re": target.UID, "message": "Please confirm or refute this finding",
				}, nil)

				var answer api.CommentResponse
				daemontest.EnvPostJSON(t, env, daemontest.IssuePathRef(project.ID, answerIssue.ShortID, "comments"), map[string]any{
					"actor": "worker", "body": "I reproduced the finding with the exact steps listed in the report above.", "reply_to": target.UID, "kind": kind,
				}, &answer.Body)

				slots := notificationSlots(t, env, asked.ID)
				assert.NotContains(t, slots, notification.MetadataKey("worker"), "the answer settles the request")
				told := slots[notification.MetadataKey("coordinator")]
				assert.Equal(t, "worker", told.From)
				assert.Equal(t, kind, told.Kind)
				assert.Equal(t, answer.Body.Comment.UID, told.Re)
			})
		}
	}
}

// A host may let a user read one project and refuse a list of all of them. The
// refusal must not hold any rows.
func TestListAllIssuesRefusedByHostReturnsNoRows(t *testing.T) {
	env := testenv.New(t)
	project := daemontest.SeedProject(t, env, "example-project")
	_, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Visible request", Author: "tester"})
	require.NoError(t, err)
	server := testenv.NewServer(httpd.Config{DB: env.DB, HostAccess: notificationProjectAccess{}})
	t.Cleanup(func() { _ = server.Close() })
	get := func(path string) *httptest.ResponseRecorder {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		request = request.WithContext(httpd.WithPrincipal(request.Context(), httpd.Principal{Kind: httpd.PrincipalHost, Subject: "example-user", Actor: "example-user"}))
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		return recorder
	}

	allowed := get(daemontest.ProjectPath(project.ID) + "/issues")
	require.Equal(t, http.StatusOK, allowed.Code, allowed.Body.String())
	assert.Contains(t, allowed.Body.String(), "Visible request")
	refused := get("/api/v1/issues")
	assert.Equal(t, http.StatusNotFound, refused.Code)
	assert.NotContains(t, refused.Body.String(), "Visible request")
}
