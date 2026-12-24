package endtoend

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestSearch_ReturnsMatchedIssues(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	realdaemon.CreateIssue(t, env, pid, "fix login crash on Safari")
	realdaemon.CreateIssue(t, env, pid, "unrelated issue")

	out := realdaemon.RunCLI(t, env, dir, "search", "login Safari")
	assert.Contains(t, out, "fix login crash on Safari")
	assert.NotContains(t, out, "unrelated issue")
}

// TestSearch_ModeFlagsMutuallyExclusive pins that --lexical/--hybrid/--semantic
// cannot be combined; each conflicting pair is a validation error.
func TestSearch_ModeFlagsMutuallyExclusive(t *testing.T) {
	pairs := [][]string{
		{"--lexical", "--hybrid"},
		{"--lexical", "--semantic"},
		{"--hybrid", "--semantic"},
	}
	for _, p := range pairs {
		args := append([]string{"search", "x"}, p...)
		_, err := realdaemon.RunCmdOutput(t, nil, args...)
		_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	}
}

// TestSearch_RejectsNonPositiveLimit covers hammer-test #5: --limit
// 0/-1 used to be silently treated as "no limit" because
// the request only set the param when limit > 0. Now mirrors
// list/ready/events/daemon-logs validation.
func TestSearch_RejectsNonPositiveLimit(t *testing.T) {
	for _, lim := range []string{"0", "-1"} {
		_, err := realdaemon.RunCmdOutput(t, nil, "search", "x", "--limit", lim)
		_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	}
}

func TestSearchMatchingComment(t *testing.T) {
	env, dir, _ := realdaemon.SetupCLIWorkspace(t)
	var created struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	out := realdaemon.RunCLI(t, env, dir, "create", "Packing list", "--body", "Order blue boxes", "--json")
	require.NoError(t, json.Unmarshal([]byte(out), &created))
	ref := created.Issue.ShortID
	const decision = "Use amber crates for the zephyr batch"
	realdaemon.RunCLI(t, env, dir, "comment", ref, "-m", decision)
	show := realdaemon.RunCLI(t, env, dir, "show", ref, "--agent")

	var got struct {
		Results []struct {
			Comment *struct{ Handle, Excerpt string } `json:"matched_comment"`
		} `json:"results"`
	}
	out, _, err := realdaemon.RunCLIWithErr(t, env, dir, "search", "zephyr", "--lexical", "--json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Len(t, got.Results, 1)
	comment := got.Results[0].Comment
	require.NotNil(t, comment)
	assert.Regexp(t, "^c:[a-z0-9]{6,26}$", comment.Handle)
	assert.Contains(t, show, " handle="+comment.Handle+" ")
	assert.Equal(t, decision, comment.Excerpt)
	out = realdaemon.RunCLI(t, env, dir, "search", "zephyr", "--lexical", "--agent")
	assert.Contains(t, out, `excerpt="Order blue boxes" comment=`+comment.Handle+` comment_excerpt="`+decision+`"`)
	out = realdaemon.RunCLI(t, env, dir, "search", "boxes zephyr", "--lexical", "--json")
	assert.NotContains(t, out, "matched_comment")
}
