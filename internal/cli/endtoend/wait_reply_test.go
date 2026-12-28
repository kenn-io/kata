package endtoend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
)

// A reply wakes the wait even while another request fills the waiter's inbox.
func TestWaitReplyOccupied(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Request", Author: "coordinator"})
	require.NoError(t, err)
	root, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "reviewer", Body: "Finding"})
	require.NoError(t, err)
	realdaemon.RunCLIAs(t, env, dir, "third", "notify", issue.ShortID, "--to", "coordinator", "--message", "Keep this question")
	realdaemon.RunCLIAs(t, env, dir, "coordinator", "notify", issue.ShortID, "--to", "worker", "--re", root.UID, "--message", "Please investigate")

	// The reply is posted after the wait's first read, which is its baseline.
	backend, err := url.Parse(env.URL)
	require.NoError(t, err)
	issuePath := fmt.Sprintf("/api/v1/projects/%d/issues/%s", pid, issue.ShortID)
	var reply sync.Once
	proxy := httptest.NewServer(&httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(backend) },
		ModifyResponse: func(resp *http.Response) error {
			if resp.Request.Method != http.MethodGet || resp.Request.URL.Path != issuePath {
				return nil
			}
			reply.Do(func() {
				assert.NoError(t, postJSONExpectOK(resp.Request.Context(), env.URL+issuePath+"/comments", map[string]any{
					"actor": "worker", "body": "I reproduced this finding with the steps above.",
					"reply_to": root.UID, "kind": "reply",
				}))
			})
			return nil
		},
	})
	t.Cleanup(proxy.Close)
	t.Setenv("KATA_INBOX_USER", "coordinator")
	clitest.ResetFlags(t)

	stdout, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), proxy.URL),
		"--workspace", dir, "--json", "wait", issue.ShortID, "--until", "reply",
		"--poll-interval", waitFastPoll, "--timeout", clitest.WaitSafetyNet)
	require.NoError(t, err)

	comments, err := env.DB.CommentsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	var out struct {
		Results []struct {
			Re string `json:"re"`
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &out))
	require.Len(t, out.Results, 1)
	assert.Equal(t, comments[1].UID, out.Results[0].Re)
}
