package issuecmd

import (
	"encoding/json/v2"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

// A sorted list keeps the order of the response. Human output shows no tree,
// which would move the child below its newer parent.
func TestList_SortOldest(t *testing.T) {
	issues := []api.IssueOut{fakeIssue("aaa1", "older child", childOf("bbb2")), fakeIssue("bbb2", "newer parent"), fakeIssue("ccc3", "newest")}
	for _, scope := range []struct {
		name, path, prefix string
		args               []string
	}{
		{"project", listPath, "", []string{"list", "--sort", "oldest", "--limit", "3"}},
		{"all", "/api/v1/issues", fakeProjectName + "#", []string{"list", "--sort", "oldest", "--limit", "3", "--all"}},
	} {
		t.Run(scope.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondList(d, completePage, issues...)

			human, _, _ := strings.Cut(d.Output(scope.args...), "\n\n")
			assert.Equal(t, "○ "+scope.prefix+"aaa1        older child (unowned)\n"+
				"○ "+scope.prefix+"bbb2        newer parent (unowned)\n"+
				"○ "+scope.prefix+"ccc3        newest (unowned)", human)
			assert.Equal(t, url.Values{"sort": {"oldest"}, "limit": {"3"}, "status": {"open"}}, d.Request("GET", scope.path).Query)

			agent := d.Output(append(scope.args, "--agent")...)
			assert.Regexp(t, `(?s)title="older child".*title="newer parent".*title=newest`, agent)

			var got struct {
				Issues []struct {
					Title string `json:"title"`
				} `json:"issues"`
			}
			require.NoError(t, json.Unmarshal([]byte(d.Output(append(scope.args, "--json")...)), &got))
			require.Len(t, got.Issues, 3)
			assert.Equal(t, []string{"older child", "newer parent", "newest"}, []string{got.Issues[0].Title, got.Issues[1].Title, got.Issues[2].Title})
		})
	}
}

func TestList_RejectsInvalidSort(t *testing.T) {
	_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "list", "--sort", "newest")
	require.Error(t, err)
	var cliErr *cli.Error
	require.ErrorAs(t, err, &cliErr)
	assert.Equal(t, cli.ExitValidation, cliErr.ExitCode)
	assert.Contains(t, cliErr.Message, "--sort must be oldest")
}
