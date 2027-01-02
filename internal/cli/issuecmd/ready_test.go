package issuecmd

import (
	"encoding/json/v2"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
)

func respondReady(d *clitest.FakeDaemon, issues ...api.IssueOut) {
	var scoped api.ReadyResponse
	scoped.Body.Issues = issues
	d.Respond(fmt.Sprintf("GET /api/v1/projects/%d/ready", fakeProjectID), scoped)
	var global api.ReadyGlobalResponse
	for _, issue := range issues {
		global.Body.Issues = append(global.Body.Issues, api.ReadyGlobalIssueOut{IssueOut: issue, ProjectName: fakeProjectName})
	}
	d.Respond("GET /api/v1/ready", global)
}

// readyScopes runs a check for one project and for --all. Both print the same
// rows, except that --all qualifies each issue with its project.
func readyScopes(t *testing.T, issues []api.IssueOut, check func(t *testing.T, d *clitest.FakeDaemon, prefix string, args ...string)) {
	t.Run("project", func(t *testing.T) {
		d := newBoundFakeDaemon(t)
		respondReady(d, issues...)
		check(t, d, "", "ready")
	})
	t.Run("all", func(t *testing.T) {
		d := newFakeDaemon(t)
		respondReady(d, issues...)
		check(t, d, fakeProjectName+"#", "ready", "--all")
	})
}

var readyFixture = []api.IssueOut{
	fakeIssue("aaa1", "plain work"),
	fakeIssue("bbb2", "urgent fix", func(i *api.IssueOut) {
		i.Priority, i.Owner, i.Labels = new(int64(1)), new("worker"), []string{"bug", "epic"}
	}),
}

func TestReadyHumanOutput(t *testing.T) {
	readyScopes(t, readyFixture, func(t *testing.T, d *clitest.FakeDaemon, prefix string, args ...string) {
		rows := "○ " + prefix + "aaa1        plain work (-)\n" +
			"○ " + prefix + "bbb2  • P1  [epic] [bug] urgent fix (worker)\n"
		footer := func(summary string) string {
			return "\n" + strings.Repeat("─", 50) + "\n" + summary + "\n\nStatus: ○ open\n"
		}
		assert.Equal(t, rows+footer("Ready: 2 issues with no active blockers"), d.Output(args...))
		assert.Equal(t, rows+footer("Ready: 2 issues with no active blockers"), d.Output(append(args, "--limit", "10")...))
		// A full page may leave out rows, so the summary must not read as a total.
		assert.Equal(t, rows+footer("Showing: 2 ready issues with no active blockers"), d.Output(append(args, "--limit", "2")...))
		assert.Equal(t, rows, d.Output(append([]string{"--quiet"}, args...)...))
	})
}

func TestReadyPrintsNoFooterWithoutRows(t *testing.T) {
	readyScopes(t, nil, func(t *testing.T, d *clitest.FakeDaemon, _ string, args ...string) {
		assert.NotContains(t, d.Output(args...), "Ready:")
	})
}

// The order of agent fields is part of the documented output, and an absent
// field is left out.
func TestReadyAgentOutput(t *testing.T) {
	readyScopes(t, readyFixture, func(t *testing.T, d *clitest.FakeDaemon, prefix string, args ...string) {
		assert.Equal(t, "OK ready count=2\n"+
			"- issue="+prefix+`aaa1 title="plain work"`+"\n"+
			"- issue="+prefix+`bbb2 priority=1 owner=worker title="urgent fix" labels=bug,epic`+"\n",
			d.Output(append([]string{"--agent"}, args...)...))
	})
}

func TestReadyJSONPassesTheRowsThrough(t *testing.T) {
	readyScopes(t, readyFixture, func(t *testing.T, d *clitest.FakeDaemon, prefix string, args ...string) {
		var got struct {
			Issues []map[string]any `json:"issues"`
		}
		require.NoError(t, json.Unmarshal([]byte(d.Output(append([]string{"--json"}, args...)...)), &got))
		require.Len(t, got.Issues, 2)
		assert.Equal(t, "aaa1", got.Issues[0]["short_id"])
		assert.NotContains(t, got.Issues[0], "number")
		if prefix != "" {
			assert.Equal(t, fakeProjectName, got.Issues[0]["project_name"])
		}
	})
}

func TestReadySendsEveryFilter(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want url.Values
	}{
		{nil, url.Values{}},
		{[]string{"--limit", "3", "--unowned"}, url.Values{"limit": {"3"}, "unowned": {"true"}}},
		{[]string{"--owner", "worker", "--sort", "priority"}, url.Values{"owner": {"worker"}, "sort": {"priority"}}},
		{[]string{"--label", "alpha", "--label", "beta", "--no-label", "delta", "--no-label", "gamma"}, url.Values{"label": {"alpha", "beta"}, "exclude_label": {"delta", "gamma"}}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			readyScopes(t, nil, func(t *testing.T, d *clitest.FakeDaemon, prefix string, args ...string) {
				d.Output(append(args, tc.args...)...)
				path := fmt.Sprintf("/api/v1/projects/%d/ready", fakeProjectID)
				if prefix != "" {
					path = "/api/v1/ready"
				}
				assert.Equal(t, tc.want, d.Request("GET", path).Query)
			})
		})
	}
}

// An agent in a bound folder can still ask for every project. The fake daemon
// fails the test if the command looks up the project of the folder.
func TestReadyAllIgnoresTheBoundProject(t *testing.T) {
	d := newFakeDaemon(t)
	require.NoError(t, config.WriteProjectConfig(d.Dir, fakeProjectName))
	respondReady(d, readyFixture...)
	assert.Contains(t, d.Output("ready", "--all"), "example-project#aaa1")
}

func TestReadyRejectsConflictingFlags(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
		exit int
	}{
		{[]string{"ready", "--unowned", "--owner", "worker"}, "--unowned and --owner are mutually exclusive", cli.ExitValidation},
		{[]string{"ready", "--all", "--project", "example-project"}, "--all is mutually exclusive with --project and --workspace", cli.ExitUsage},
		{[]string{"ready", "--all", "--workspace", "."}, "--all is mutually exclusive with --project and --workspace", cli.ExitUsage},
		{[]string{"ready", "--limit", "-1"}, "--limit must be non-negative", cli.ExitValidation},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			_, _, err := clitest.NewFakeDaemon(t).Run(tc.args...)
			assert.Equal(t, tc.want, clitest.RequireCLIError(t, err, tc.exit).Message)
		})
	}
}
