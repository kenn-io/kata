package issueapi_test

import (
	"net/http"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
)

func TestIssueScopedShowKeepsReplyWithinSubtree(t *testing.T) {
	env, project, source, targetComment, _ := daemontest.ScopedReplyFixture(t, false)
	path := "/api/v1/projects/" + strconv.FormatInt(project.ID, 10) + "/issues/" + source.ShortID
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil,
		map[string]string{"Authorization": "Bearer worker-token"})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	require.Contains(t, string(body), `"reply_to_uid":"`+targetComment.UID+`"`,
		"a visible reply target remains available inside the token subtree")
}

func TestIssueScopedShowHidesReplyToMissingTarget(t *testing.T) {
	env, project, source, targetComment, _ := daemontest.ScopedReplyFixture(t, true)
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

func TestTypedSelectorsDoNotDiscloseOutsideSubtree(t *testing.T) {
	env, project, source, target, reply := daemontest.ScopedReplyFixture(t, true)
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
	env, project, source, outsideComment, _ := daemontest.ScopedReplyFixture(t, true)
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
	env, project, source, targetComment, _ := daemontest.ScopedReplyFixture(t, true)
	path := "/api/v1/projects/" + strconv.FormatInt(project.ID, 10) + "/issues/" + source.ShortID
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil,
		map[string]string{"Authorization": "Bearer bootstrap-token"})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	require.Contains(t, string(body), `"reply_to_uid":"`+targetComment.UID+`"`)
	require.Contains(t, string(body), `"reply_kind":"reply"`)
}
