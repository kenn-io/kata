package commands

import (
	"encoding/json"
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

// TestCreate_WithMetadataPersists pins that `kata create --meta key=value`
// forwards metadata that round-trips on show --json.
func TestCreate_WithMetadataPersists(t *testing.T) {
	env, dir, _ := clitest.SetupCLIWorkspace(t)

	short := clitest.RunCLI(t, env, dir, "--quiet", "create", "meta issue",
		"--meta", "work.branch=feature/x",
		"--meta", "work.attention=stuck")
	short = trimLine(short)

	out := clitest.RunCLI(t, env, dir, "--json", "show", short)
	var resp struct {
		Issue struct {
			Metadata map[string]jsontext.Value `json:"metadata"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	assert.JSONEq(t, `"feature/x"`, string(resp.Issue.Metadata["work.branch"]))
	assert.JSONEq(t, `"stuck"`, string(resp.Issue.Metadata["work.attention"]))
}

// TestCreate_MetaMissingEqualsIsUsageError pins that a --meta without "=" is a
// local usage error.
func TestCreate_MetaMissingEqualsIsUsageError(t *testing.T) {
	env, dir, _ := clitest.SetupCLIWorkspace(t)
	_, err := clitest.RunCLICapture(t, env, dir, "create", "bad meta", "--meta", "noequals")
	require.Error(t, err)
	_ = clitest.RequireCLIError(t, err, cli.ExitUsage)
}

// TestList_MetaFilterEquality pins `kata list --meta key=value`.
func TestList_MetaFilterEquality(t *testing.T) {
	env, dir, _ := clitest.SetupCLIWorkspace(t)
	stuck := trimLine(clitest.RunCLI(t, env, dir, "--quiet", "create", "stuck one",
		"--meta", "work.attention=stuck"))
	_ = clitest.RunCLI(t, env, dir, "--quiet", "create", "ok one", "--meta", "work.attention=ok")

	out := clitest.RunCLI(t, env, dir, "list", "--meta", "work.attention=stuck")
	assert.Contains(t, out, stuck)
	assert.NotContains(t, out, "ok one")
	assert.Contains(t, out, "stuck one")
}

func TestList_MetaFilterPRStateOnClosedIssues(t *testing.T) {
	env, dir, _ := clitest.SetupCLIWorkspace(t)
	for _, state := range []string{"open", "draft", "queued", "merged"} {
		ref := trimLine(clitest.RunCLI(t, env, dir, "--quiet", "create", state+" PR", "--meta", "work.pr_state=open"))
		clitest.RunCLI(t, env, dir, "close", ref, "--done", "--message", "completed the work for this closed issue fixture", "--commit", "abc1234")
		if state == "merged" {
			clitest.RunCLI(t, env, dir, "meta", "set", ref, "work.pr_state", state)
		}
	}
	out := clitest.RunCLI(t, env, dir, "list", "--status", "closed", "--meta", "work.pr_state=open")
	assert.Contains(t, out, "open PR")
	assert.Contains(t, out, "draft PR")
	assert.Contains(t, out, "queued PR")
	assert.NotContains(t, out, "merged PR")
	assert.Contains(t, clitest.RunCLI(t, env, dir, "list", "--status", "closed", "--meta", "work.pr_state=merged"), "merged PR")
}

// TestList_MetaFilterPresence pins `kata list --meta key` (presence).
func TestList_MetaFilterPresence(t *testing.T) {
	env, dir, _ := clitest.SetupCLIWorkspace(t)
	_ = clitest.RunCLI(t, env, dir, "--quiet", "create", "branched", "--meta", "work.branch=feature/x")
	_ = clitest.RunCLI(t, env, dir, "--quiet", "create", "unbranched")

	out := clitest.RunCLI(t, env, dir, "list", "--meta", "work.branch")
	assert.Contains(t, out, "branched")
	assert.NotContains(t, out, "unbranched")
}

func TestList_RepeatedMetaFiltersRequireEveryMatch(t *testing.T) {
	env, dir, _ := clitest.SetupCLIWorkspace(t)
	_ = clitest.RunCLI(t, env, dir, "--quiet", "create", "matching metadata",
		"--meta", "team=core", "--meta", "tier=one")
	_ = clitest.RunCLI(t, env, dir, "--quiet", "create", "partial metadata",
		"--meta", "team=core")

	out := clitest.RunCLI(t, env, dir, "list", "--meta", "team=core", "--meta", "tier=one")
	assert.Contains(t, out, "matching metadata")
	assert.NotContains(t, out, "partial metadata")
}

// TestShow_HumanRendersMetadataSection pins the human-mode metadata section.
func TestShow_HumanRendersMetadataSection(t *testing.T) {
	env, dir, _ := clitest.SetupCLIWorkspace(t)
	short := trimLine(clitest.RunCLI(t, env, dir, "--quiet", "create", "with meta",
		"--meta", "work.branch=feature/x"))

	out := clitest.RunCLI(t, env, dir, "show", short)
	assert.Contains(t, out, "--- metadata ---")
	assert.Contains(t, out, `work.branch = "feature/x"`)
}

// TestShow_HumanOmitsMetadataSectionWhenEmpty pins that no section renders when
// the issue has no metadata.
func TestShow_HumanOmitsMetadataSectionWhenEmpty(t *testing.T) {
	env, dir, _ := clitest.SetupCLIWorkspace(t)
	short := trimLine(clitest.RunCLI(t, env, dir, "--quiet", "create", "plain"))

	out := clitest.RunCLI(t, env, dir, "show", short)
	assert.NotContains(t, out, "--- metadata ---")
}

// TestShow_AgentRendersMetadataRows pins agent-mode metadata rows.
func TestShow_AgentRendersMetadataRows(t *testing.T) {
	env, dir, _ := clitest.SetupCLIWorkspace(t)
	short := trimLine(clitest.RunCLI(t, env, dir, "--quiet", "create", "agent meta",
		"--meta", "work.attention=stuck"))

	out := clitest.RunCLI(t, env, dir, "--agent", "show", short)
	assert.Contains(t, out, "Metadata:")
	// The value is compact JSON (`"stuck"`) passed through AgentValue, which
	// escapes the embedded quotes like every other agent row.
	assert.Contains(t, out, `- key=work.attention value="\"stuck\""`)
}

// trimLine strips a single trailing newline from quiet-mode output.
func trimLine(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}
