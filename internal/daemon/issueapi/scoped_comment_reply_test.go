package issueapi_test

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func TestIssueScopedShowKeepsReplyWithinSubtree(t *testing.T) {
	env, project, source, targetComment, _ := scopedReplyFixture(t, false)
	path := "/api/v1/projects/" + strconv.FormatInt(project.ID, 10) + "/issues/" + source.ShortID
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil,
		map[string]string{"Authorization": "Bearer worker-token"})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	require.Contains(t, string(body), `"reply_to_uid":"`+targetComment.UID+`"`,
		"a visible reply target remains available inside the token subtree")
}

func TestIssueScopedCommentResponsesRedactOutsideReplyTargets(t *testing.T) {
	env, project, source, targetComment, replyComment := scopedReplyFixture(t, true)
	base := "/api/v1/projects/" + strconv.FormatInt(project.ID, 10) + "/issues/" + source.ShortID
	headers := map[string]string{"Authorization": "Bearer worker-token"}

	tests := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{name: "show", method: http.MethodGet, path: base},
		{name: "snapshot", method: http.MethodGet,
			path: "/api/v1/ui/snapshot?view=all-open&selected_issue_uid=" + source.UID},
		{name: "comment edit", method: http.MethodPatch, path: base + "/comments/" + replyComment.UID,
			body: map[string]string{"actor": "worker", "body": "Updated reply"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resp, body := daemontest.EnvDoRaw(t, env, test.method, test.path, test.body, headers)
			require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
			require.NotContains(t, string(body), targetComment.UID,
				"response must omit the inaccessible target identity")
			require.NotContains(t, string(body), `"reply_to_uid"`)
			require.NotContains(t, string(body), `"reply_kind"`)
		})
	}
}

func TestIssueScopedShowHidesReplyToMissingTarget(t *testing.T) {
	env, project, source, targetComment, _ := scopedReplyFixture(t, true)
	_, err := env.DB.EnableProjectFederation(t.Context(), project.ID, "coordinator")
	require.NoError(t, err)
	_, err = env.DB.PurgeIssue(t.Context(), targetComment.IssueID, "coordinator", nil)
	require.NoError(t, err)

	path := "/api/v1/projects/" + strconv.FormatInt(project.ID, 10) + "/issues/" + source.ShortID
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil,
		map[string]string{"Authorization": "Bearer worker-token"})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	require.NotContains(t, string(body), targetComment.UID,
		"a reply to a missing target must fail closed for a scoped caller")
	require.NotContains(t, string(body), `"reply_to_uid"`)
	require.NotContains(t, string(body), `"reply_kind"`)
}

func scopedReplyFixture(t *testing.T, targetOutsideSubtree bool) (
	*testenv.Env, db.Project, db.Issue, db.Comment, db.Comment,
) {
	t.Helper()
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, env.DB, project.ID, "Allowed root", nil)
	source := testfix.CreateIssue(t, env.DB, project.ID, "Reply source", &root)
	var target db.Issue
	if targetOutsideSubtree {
		target = testfix.CreateIssue(t, env.DB, project.ID, "Outside target", nil)
	} else {
		target = testfix.CreateIssue(t, env.DB, project.ID, "Inside target", &root)
	}
	targetComment, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: target.ID, Author: "coordinator", Body: "Target comment",
	})
	require.NoError(t, err)
	replyComment, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: source.ID, Author: "worker", Body: "Reply comment",
		ReplyToUID: targetComment.UID, ReplyKind: "reply",
	})
	require.NoError(t, err)
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "worker-token", Actor: "worker", AdminActor: db.BootstrapActor,
		Scope: &db.APITokenScope{
			Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID,
		},
		ExpiresAt: new(time.Now().UTC().Add(time.Hour)),
	})
	require.NoError(t, err)
	return env, project, source, targetComment, replyComment
}

func TestTypedSelectorsDoNotDiscloseOutsideSubtree(t *testing.T) {
	env, project, source, target, reply := scopedReplyFixture(t, true)
	base := "/api/v1/projects/" + strconv.FormatInt(project.ID, 10) + "/issues/" + source.ShortID
	headers := map[string]string{"Authorization": "Bearer worker-token"}
	response, body := daemontest.EnvDoRaw(t, env, http.MethodGet, base+"?thread="+reply.UID, nil, headers)
	require.Equal(t, http.StatusOK, response.StatusCode, string(body))
	require.NotContains(t, string(body), target.UID)
	require.NotContains(t, string(body), "reply_kind")
	response, body = daemontest.EnvDoRaw(t, env, http.MethodGet, base+"?thread="+target.UID, nil, headers)
	require.Equal(t, http.StatusNotFound, response.StatusCode, string(body))
	response, body = daemontest.EnvDoRaw(t, env, http.MethodPost, base+"/comments", map[string]string{"body": "Answer", "reply_to": target.UID, "kind": "reply"}, headers)
	require.Equal(t, http.StatusNotFound, response.StatusCode, string(body))
}

func TestScopedInboundExcludesRepliesOutsideSubtree(t *testing.T) {
	env, project, source, outsideComment, _ := scopedReplyFixture(t, true)
	finding, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: source.ID, Author: "coordinator", Body: "Finding on the selected issue",
	})
	require.NoError(t, err)
	visibleReply, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: source.ID, Author: "worker", Body: "Visible response",
		ReplyToUID: finding.UID, ReplyKind: "reply",
	})
	require.NoError(t, err)
	outsideReply, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: outsideComment.IssueID, Author: "worker", Body: "Outside response",
		ReplyToUID: finding.UID, ReplyKind: "reply",
	})
	require.NoError(t, err)
	path := "/api/v1/projects/" + strconv.FormatInt(project.ID, 10) + "/issues/" + source.ShortID +
		"?inbound=coordinator"

	resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil,
		map[string]string{"Authorization": "Bearer bootstrap-token"})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	require.Contains(t, string(body), outsideReply.UID, "an unscoped caller sees every inbound reply")

	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil,
		map[string]string{"Authorization": "Bearer worker-token"})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	require.Contains(t, string(body), visibleReply.UID)
	require.NotContains(t, string(body), outsideReply.UID,
		"inbound replies from outside the token subtree must stay hidden")
}

func TestUnscopedShowKeepsReplyFields(t *testing.T) {
	env, project, source, targetComment, _ := scopedReplyFixture(t, true)
	path := "/api/v1/projects/" + strconv.FormatInt(project.ID, 10) + "/issues/" + source.ShortID
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil,
		map[string]string{"Authorization": "Bearer bootstrap-token"})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	require.Contains(t, string(body), `"reply_to_uid":"`+targetComment.UID+`"`)
	require.Contains(t, string(body), `"reply_kind":"reply"`)
}
