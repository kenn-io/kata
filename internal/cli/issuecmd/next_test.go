package issuecmd

import (
	"encoding/json/v2"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

var nextFixture = fakeIssue("bbb2", "urgent fix", func(i *api.IssueOut) {
	i.Priority, i.Owner, i.Labels = new(int64(0)), new("worker"), []string{"bug"}
	i.Body, i.Metadata = "Detailed issue context.", `{"work.mode":"full"}`
})

func TestNextOutput(t *testing.T) {
	readyScopes(t, []api.IssueOut{nextFixture}, func(t *testing.T, d *clitest.FakeDaemon, prefix string, args ...string) {
		args = append([]string{"next"}, args[1:]...)
		assert.Equal(t, "○ "+prefix+"bbb2  • P0  urgent fix (worker)\n", d.Output(args...))
		assert.Equal(t, "OK next issue="+prefix+`bbb2 priority=0 owner=worker title="urgent fix"`+"\n", d.Output(append(args, "--agent")...))

		var got map[string]any
		require.NoError(t, json.Unmarshal([]byte(d.Output(append(args, "--json")...)), &got))
		assert.NotContains(t, got, "issues")
		issue, _ := got["issue"].(map[string]any)
		assert.Equal(t, "bbb2", issue["short_id"])
		assert.Equal(t, "urgent fix", issue["title"])
		if prefix != "" {
			assert.Equal(t, fakeProjectName, issue["project_name"])
		}
	})
}

func TestNextAgentOutputOmitsAbsentFields(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondReady(d, fakeIssue("aaa1", "plain work"))
	assert.Equal(t, "OK next issue=aaa1 title=\"plain work\"\n", d.Output("--agent", "next"))
}

// With an empty queue, --full prints the same as without it. The fake daemon
// fails the test if the command then asks for an issue.
func TestNext_EmptyOutputs(t *testing.T) {
	readyScopes(t, nil, func(t *testing.T, d *clitest.FakeDaemon, _ string, args ...string) {
		args = append([]string{"next"}, args[1:]...)
		for _, full := range [][]string{nil, {"--full"}} {
			run := func(mode ...string) string { return d.Output(append(append(mode, args...), full...)...) }
			assert.Equal(t, "No ready issues.\n", run())
			assert.Equal(t, "OK next found=false\n", run("--agent"))
			var got map[string]any
			require.NoError(t, json.Unmarshal([]byte(run("--json")), &got))
			assert.Contains(t, got, "issue")
			assert.Nil(t, got["issue"])
			assert.NotContains(t, got, "issues")
		}
	})
}

// --full prints the issue as show does. With --all, the command must look up the
// project of the selected issue first, because the folder is not bound to it.
func TestNextFull(t *testing.T) {
	readyScopes(t, []api.IssueOut{nextFixture}, func(t *testing.T, d *clitest.FakeDaemon, prefix string, args ...string) {
		t.Setenv("KATA_TEAMMATE", "")
		if prefix != "" {
			respondResolve(d, fakeProjectName)
		}
		show := fakeShow(nextFixture)
		show.Body.Labels = []db.IssueLabel{{Label: "bug"}, {Label: "ready"}}
		show.Body.Comments = []api.CommentOut{{
			UID: "01HZNQ7VFPK1XGD8R5MABCCMT1", Author: "tester", Body: "Detailed comment record.", CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
			Handle: "c:abcmt1", IssueUID: nextFixture.UID, IssueShortID: "bbb2",
		}}
		show.Body.Links = []api.LinkOut{{
			Type: "related",
			From: api.LinkPeer{UID: nextFixture.UID, ShortID: "bbb2", Project: fakeProjectName, QualifiedID: fakeProjectName + "#bbb2"},
			To:   api.LinkPeer{UID: "01HZNQ7VFPK1XGD8R5MABCPEER", ShortID: "peer", Project: "spoke-project", QualifiedID: "spoke-project#peer"},
		}}
		respondShow(d, show)
		args = append([]string{"next", "--full"}, args[1:]...)

		human := d.Output(args...)
		assert.Contains(t, human, "example-project#bbb2  urgent fix  [open]  by tester\n")
		assert.Contains(t, human, "Detailed issue context.\n")
		assert.Contains(t, human, "--- comments ---\n")
		assert.Contains(t, human, "Detailed comment record.\n")
		assert.Contains(t, human, "--- labels ---\nbug, ready\n")
		assert.Contains(t, human, "--- metadata ---\nwork.mode = \"full\"\n")
		assert.Contains(t, human, "related: spoke-project#peer\n")
		assert.NotContains(t, human, "• P0", "--full replaces the row")

		agent := d.Output(append(args, "--agent")...)
		assert.True(t, strings.HasPrefix(agent, "OK next example-project#bbb2\n"), agent)
		assert.Contains(t, agent, "Issue: example-project#bbb2 \"urgent fix\"\n")
		assert.Contains(t, agent, "Status: open\n")
		assert.Contains(t, agent, "Labels: bug,ready\n")
		assert.Contains(t, agent, "Priority: 0\n")
		assert.Contains(t, agent, "Body:\n```text\nDetailed issue context.\n```\n")
		assert.Contains(t, agent, "Comments:\n- uid=01HZNQ7VFPK1XGD8R5MABCCMT1 author=tester handle=c:abcmt1 issue_uid="+nextFixture.UID+" issue_short_id=bbb2 ")
		assert.Contains(t, agent, " created_at=2026-01-02T03:04:05Z author_filter=tester\n")
		assert.Contains(t, agent, "Detailed comment record.")

		var got struct {
			Issue    map[string]any   `json:"issue"`
			Comments []map[string]any `json:"comments"`
			Labels   []map[string]any `json:"labels"`
			Links    []map[string]any `json:"links"`
		}
		require.NoError(t, json.Unmarshal([]byte(d.Output(append(args, "--json")...)), &got))
		assert.Equal(t, "bbb2", got.Issue["short_id"])
		assert.Len(t, got.Comments, 1)
		assert.Len(t, got.Labels, 2)
		assert.Len(t, got.Links, 1)
		if prefix != "" {
			var resolve map[string]any
			d.Requests("POST", "/api/v1/projects/resolve")[0].Decode(t, &resolve)
			assert.Equal(t, fakeProjectName, resolve["name"])
		}
	})
}

func TestNextFull_UsesEffectiveOwnerForExpiredClaim(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "")
	expiredAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	// ready evaluates effective ownership and omits the expired owner/expiry,
	// while show still returns the stored owner/expiry until cleanup runs.
	readyRow := fakeIssue("exp1", "expired claim task", func(i *api.IssueOut) {
		i.Body = "Task body."
	})
	storedRow := fakeIssue("exp1", "expired claim task", func(i *api.IssueOut) {
		i.Owner = new("previous-worker")
		i.AssignmentExpiresOn = new(expiredAt)
		i.Body = "Task body."
	})

	d := newBoundFakeDaemon(t)
	respondReady(d, readyRow)
	respondShow(d, fakeShow(storedRow))

	human := d.Output("next", "--unowned", "--full")
	assert.Contains(t, human, "example-project#exp1  expired claim task  [open]  by tester\n")
	assert.NotContains(t, human, "owner:")
	assert.NotContains(t, human, "previous-worker")

	agent := d.Output("next", "--unowned", "--full", "--agent")
	assert.Contains(t, agent, "OK next example-project#exp1\n")
	assert.NotContains(t, agent, "Owner:")
	assert.NotContains(t, agent, "Assignment-Expires-On:")
	assert.NotContains(t, agent, "previous-worker")

	var got struct {
		Issue map[string]any `json:"issue"`
	}
	require.NoError(t, json.Unmarshal([]byte(d.Output("next", "--unowned", "--full", "--json")), &got))
	assert.NotContains(t, got.Issue, "owner")
	assert.NotContains(t, got.Issue, "assignment_expires_on")
}

func TestNextFull_AllFromOtherWorkspaceKeepsQualifiedRef(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "")
	d := newFakeDaemon(t)
	require.NoError(t, config.WriteProjectConfig(d.Dir, "demo"))
	selected := fakeIssue("abcd", "Finish billing export", func(i *api.IssueOut) {
		i.ProjectID = 99
		i.Priority = new(int64(1))
		i.Body = "Export details."
	})
	var global api.ReadyGlobalResponse
	global.Body.Issues = []api.ReadyGlobalIssueOut{{IssueOut: selected, ProjectName: "sample"}}
	d.Respond("GET /api/v1/ready", global)
	d.Respond("POST /api/v1/projects/resolve", api.ResolveProjectResponse{Body: api.ProjectResolveBody{
		Project: fakeProject(99, "01HZNQ7VFPK1XGD8R5MABCD499", "sample"),
	}})
	d.Respond("GET /api/v1/projects/99/issues/abcd", fakeShow(selected))

	agent := d.Output("next", "--all", "--full", "--agent")
	assert.True(t, strings.HasPrefix(agent, "OK next sample#abcd\n"), agent)
	assert.Contains(t, agent, "Issue: sample#abcd \"Finish billing export\"\n")

	human := d.Output("next", "--all", "--full")
	assert.Contains(t, human, "sample#abcd  Finish billing export  [open]  by tester\n")
}

// next asks the daemon for one issue in priority order.
func TestNextSendsEveryFilter(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want url.Values
	}{
		{nil, url.Values{}},
		{[]string{"--unowned"}, url.Values{"unowned": {"true"}}},
		{[]string{"--owner", "alice"}, url.Values{"owner": {"alice"}}},
		{[]string{"--label", "bug", "--label", "ui", "--no-label", "parked", "--no-label", "wont"}, url.Values{"label": {"bug", "ui"}, "exclude_label": {"parked", "wont"}}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			tc.want.Set("limit", "1")
			tc.want.Set("sort", "priority")
			readyScopes(t, nil, func(t *testing.T, d *clitest.FakeDaemon, prefix string, args ...string) {
				d.Output(append(append([]string{"next"}, args[1:]...), tc.args...)...)
				path := fakeProjectPath + "/ready"
				if prefix != "" {
					path = "/api/v1/ready"
				}
				assert.Equal(t, tc.want, d.Request("GET", path).Query)
			})
		})
	}
}

func TestNextRejectsInvalidFlags(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
		exit int
	}{
		{[]string{"next", "--unowned", "--owner", "alice"}, "--unowned and --owner are mutually exclusive", cli.ExitValidation},
		{[]string{"--project", "anything", "next", "--all"}, "--all is mutually exclusive with --project and --workspace", cli.ExitUsage},
	} {
		_, _, err := clitest.NewFakeDaemon(t).Run(tc.args...)
		assert.Equal(t, tc.want, clitest.RequireCLIError(t, err, tc.exit).Message)
	}
	_, _, err := clitest.NewFakeDaemon(t).Run("next", "--limit", "1")
	assert.ErrorContains(t, err, "unknown flag: --limit")
	for _, flag := range []string{"--label", "--no-label"} {
		t.Run(flag, func(t *testing.T) {
			d := newBoundFakeDaemon(t, withAPIVersion("0.156.0"))
			_, _, err := d.Run("next", "--claim", "--ttl", "2h", flag, "")
			require.ErrorContains(t, err, flag+" must not be empty")
		})
	}
}

func TestNextClaimOldDaemon(t *testing.T) {
	d := newBoundFakeDaemon(t, withAPIVersion("0.156.0"))
	_, _, err := d.Run("next", "--claim", "--ttl", "2h")
	require.ErrorContains(t, err, "0.157.0")
}

func TestNextClaimResponse(t *testing.T) {
	t.Setenv("KATA_HTTP_TIMEOUT", "")
	d := newBoundFakeDaemon(t)
	const path = "/api/v1/projects/7/ready/actions/claim"
	d.Respond("POST "+path, api.ClaimNextReadyIssueResponseBody{Issue: &nextFixture, Held: true, Changed: true})
	require.Equal(t, "bbb2\n", d.Output("next", "--claim", "--ttl", "2h", "--label", " bug", "--quiet", "--agent", "--idempotency-key", "run"))
	req := d.Request("POST", path)
	require.Equal(t, "run", req.Header.Get("Idempotency-Key"))
	budget, err := strconv.Atoi(req.Header.Get(api.RequestTimeoutHeader))
	require.NoError(t, err)
	assert.Greater(t, budget, int(cli.DefaultHTTPTimeout.Milliseconds()))
	assert.LessOrEqual(t, budget, 15_000)
	var body api.ClaimNextReadyIssueRequestBody
	req.Decode(t, &body)
	require.Equal(t, []string{"bug"}, body.Labels)
	require.Equal(t, int64(7200), body.TTLSeconds)

	d = newBoundFakeDaemon(t)
	d.Respond("POST "+path, api.ClaimNextReadyIssueResponseBody{Issue: &nextFixture})
	stdout, _, err := d.Run("next", "--claim", "--ttl", "2h", "--idempotency-key", "run", "--agent")
	require.ErrorContains(t, err, "no longer hold")
	require.Contains(t, stdout, "changed=false held=false")
}
