package issuecmd

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

const fakeCreatePath = "/api/v1/projects/name:" + fakeProjectName + "/issues"

func TestCreateSendsMetadata(t *testing.T) {
	d := newBoundFakeDaemon(t)
	var created api.MutationResponse
	created.Body.Issue, created.Body.Changed = fakeStoredIssue("abc4", "meta issue"), true
	d.Respond("POST "+fakeCreatePath, created)
	assert.Equal(t, "abc4\n", d.Output("--quiet", "create", "meta issue", "--meta", "work.branch=feature/x", "--meta", "work.attention=stuck"))
	var sent api.CreateIssueRequest
	d.Request("POST", fakeCreatePath).Decode(t, &sent.Body)
	assert.Equal(t, "meta issue", sent.Body.Title)
	assert.Equal(t, api.JSONRawMap{"work.branch": []byte(`"feature/x"`), "work.attention": []byte(`"stuck"`)}, sent.Body.Metadata)
}

func TestCreateReportsRefusedMetadata(t *testing.T) {
	d := newBoundFakeDaemon(t)
	const message = "work.pr_state must be one of: open, merged, closed"
	d.RespondStatus("POST "+fakeCreatePath, http.StatusBadRequest, fakeError(http.StatusBadRequest, "invalid_metadata_value", message))
	_, _, err := d.Run("create", "invalid state", "--meta", "work.pr_state=approved")
	assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitValidation).Message, message)
}

func TestCreateRejectsMetadataWithoutAValue(t *testing.T) {
	_, _, err := clitest.NewFakeDaemon(t).Run("create", "bad meta", "--meta", "noequals")
	assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitUsage).Message, "noequals")
}

func TestListSendsMetadataFilters(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want url.Values
	}{
		{[]string{"--meta", "work.attention=stuck"}, url.Values{"meta": {"work.attention=stuck"}, "status": {"open"}}},
		{[]string{"--meta", "work.branch"}, url.Values{"meta": {"work.branch"}, "status": {"open"}}},
		{[]string{"--meta", "team=core", "--meta", "tier=one"}, url.Values{"meta": {"team=core", "tier=one"}, "status": {"open"}}},
		{[]string{"--status", "closed", "--meta", "work.pr_state=merged"}, url.Values{"meta": {"work.pr_state=merged"}, "status": {"closed"}}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			var listed api.ListIssuesResponse
			listed.Body.Complete = true
			listed.Body.Issues = []api.IssueOut{fakeIssue("abc4", "stuck one")}
			d.Respond("GET /api/v1/projects/7/issues", listed)
			assert.Contains(t, d.Output(append([]string{"list"}, tc.args...)...), "stuck one")
			sent := d.Request("GET", "/api/v1/projects/7/issues").Query
			assert.Equal(t, tc.want, url.Values{"meta": sent["meta"], "status": sent["status"]})
		})
	}
}

// trimLine strips a single trailing newline from quiet-mode output.
func trimLine(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}
