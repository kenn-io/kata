package webapi_test

import (
	"net/http"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
)

func TestIssueScopedCommentResponsesRedactOutsideReplyTargets(t *testing.T) {
	env, project, source, targetComment, replyComment := daemontest.ScopedReplyFixture(t, true)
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
