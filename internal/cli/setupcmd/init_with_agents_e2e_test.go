package setupcmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/agentguide"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/testenv"
)

// These exercise `kata init --with-agents` as a user would run it: the real
// CLI command against a live daemon, in three realistic shapes — a brand-new
// repo, an existing repo that already keeps agent docs, and a migration from
// Beads. They complement the focused unit tests in init_test.go.

// TestE2E_InitWithAgents_NewEmptyRepo is the happy path: a fresh git repo with
// no agent docs. init binds the project and writes AGENTS.md, and does not
// fabricate a CLAUDE.md.
func TestE2E_InitWithAgents_NewEmptyRepo(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	out := realdaemon.RunCLI(t, env, dir, "init", "--with-agents")
	assert.Contains(t, out, "project")

	assert.FileExists(t, filepath.Join(dir, ".kata.toml"))

	content, err := os.ReadFile(filepath.Join(dir, "AGENTS.md")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(content), agentguide.BlockBegin)
	assert.Contains(t, string(content), agentguide.BlockEnd)
	assert.Contains(t, string(content), agentguide.Contract)

	// kata writes AGENTS.md only; it does not invent a CLAUDE.md.
	assert.NoFileExists(t, filepath.Join(dir, "CLAUDE.md"))
}

func TestE2E_QuickstartContractDoesNotInitializeWorkspace(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	dir := t.TempDir()

	out, err := realdaemon.RunCLICapture(t, env, dir,
		"quickstart", "--format", "contract", "--workspace", dir)
	require.NoError(t, err)
	assert.Contains(t, out, agentguide.Contract)
	assert.NoFileExists(t, filepath.Join(dir, ".kata.toml"))
	assert.NoFileExists(t, filepath.Join(dir, "AGENTS.md"))
	assert.NoDirExists(t, filepath.Join(dir, ".codex"))
}

// TestE2E_InitWithAgents_PreservesExistingAgentDocs runs init in a repo that
// already ships a CLAUDE.md and an AGENTS.md full of unrelated guidance. Both
// files keep their existing content and gain kata's appended block.
func TestE2E_InitWithAgents_PreservesExistingAgentDocs(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	claude := "# Claude guidance\n\nProject-specific Claude rules. Leave this file alone.\n"
	agents := "# Agent guidance\n\n## Build\n\nRun `make build` before pushing.\n\n## Conventions\n\nTabs, not spaces.\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte(claude), 0o644)) //nolint:gosec // test fixture under TempDir
	require.NoError(t, os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(agents), 0o644)) //nolint:gosec // test fixture under TempDir

	realdaemon.RunCLI(t, env, dir, "init", "--with-agents")

	// CLAUDE.md is part of the managed surface when it already exists.
	gotClaude, err := os.ReadFile(filepath.Join(dir, "CLAUDE.md")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(gotClaude), "Project-specific Claude rules.")
	assert.Contains(t, string(gotClaude), agentguide.BlockBegin)

	// AGENTS.md keeps every pre-existing section and gains kata's block.
	gotAgents, err := os.ReadFile(filepath.Join(dir, "AGENTS.md")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	got := string(gotAgents)
	assert.Contains(t, got, "# Agent guidance")
	assert.Contains(t, got, "Run `make build` before pushing.")
	assert.Contains(t, got, "Tabs, not spaces.")
	assert.Contains(t, got, agentguide.BlockBegin)
	assert.Contains(t, got, agentguide.Contract)
}
