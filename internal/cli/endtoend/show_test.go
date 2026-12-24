package endtoend

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestShow_AgentOutputRendersIssueBodyLabelsAndComments(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "")
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	type createResp struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	created := clitest.PostJSON[createResp](t, env.URL+"/api/v1/projects/"+clitest.Itoa(pid)+"/issues",
		map[string]any{
			"actor":    "tester",
			"title":    "Safari callback",
			"body":     "Safari can double-submit the callback.",
			"priority": int64(2),
			"labels":   []string{"bug", "safari"},
		})
	realdaemon.RunCLI(t, env, dir, "--as", "tester", "comment", created.Issue.ShortID, "--body", "Reproduced on macOS.")

	out := realdaemon.RunCLI(t, env, dir, "--agent", "show", created.Issue.ShortID)

	assert.Contains(t, out, "OK show kata#"+created.Issue.ShortID+"\n")
	assert.Contains(t, out, "Issue: kata#"+created.Issue.ShortID+" \"Safari callback\"\n")
	assert.Contains(t, out, "Status: open\n")
	assert.Contains(t, out, "Labels: bug,safari\n")
	assert.Contains(t, out, "Priority: 2\n")
	assert.Contains(t, out, "Body:\n```text\nSafari can double-submit the callback.\n```\n")
	assert.Regexp(t, regexp.MustCompile(`(?m)^- uid=[0-9A-HJKMNP-TV-Z]{26} author=tester handle=c:[0-9a-hjkmnp-tv-z]{6,26} issue_uid=[0-9A-HJKMNP-TV-Z]{26} issue_short_id=[0-9a-z]{4,26} attributed_teammate="" creation="attribution=legacy source=tester" created_at=[^ \n]+ author_filter=tester$`), out)
	assert.Contains(t, out, "\n```text\nReproduced on macOS.\n```")
	assert.NotContains(t, out, "Owner:")
}

func TestBriefIncludesParentBodyAndBlockerState(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	created := clitest.PostJSON[struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}](t, env.URL+"/api/v1/projects/"+clitest.Itoa(pid)+"/issues", map[string]any{"actor": "tester", "title": "parent task", "body": "parent specification"})
	parent := created.Issue.ShortID
	child := realdaemon.CreateIssue(t, env, pid, "child task")
	blocker := realdaemon.CreateIssue(t, env, pid, "blocking task")
	realdaemon.CreateLinkViaHTTP(t, env, pid, child, "parent", parent)
	realdaemon.CreateLinkViaHTTP(t, env, pid, blocker, "blocks", child)

	out := realdaemon.RunCLI(t, env, dir, "--agent", "brief", child)

	assert.Contains(t, out, "Parent body:")
	assert.Contains(t, out, "parent specification")
	assert.Contains(t, out, "kind=parent ref=kata#"+parent+" ")
	assert.Contains(t, out, "kind=blocked-by ref=kata#"+blocker+" ")
	assert.Contains(t, out, "status=open")
}
