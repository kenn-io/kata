package setupcmd

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"

	"go.kenn.io/kata/internal/agentguide"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestAgentHooksStatusDiscoversWorkspaceFromSubdirectory(t *testing.T) {
	isolateAgentHookHomes(t)
	repo := t.TempDir()
	clitest.RunGit(t, repo, "init", "-q")
	clitest.RunGit(t, repo, "config", "user.name", "Example Actor")
	clitest.RunGit(t, repo, "config", "user.email", "actor@example.invalid")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte(agentguide.BlockBegin+"\nfixture\n"+agentguide.BlockEnd), 0o600))
	clitest.RunGit(t, repo, "add", "AGENTS.md")
	clitest.RunGit(t, repo, "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	workspaceConfig := filepath.Join(repo, ".codex", "hooks.json")
	installHookFixture(t, agenthook.AgentCodex, workspaceConfig, "kata", legacyAgentContractHookSource, agenthook.Hook{Event: agenthook.EventSessionStart})
	userConfig, err := agenthook.ConfigPath(agenthook.AgentCodex)
	require.NoError(t, err)
	installHookFixture(t, agenthook.AgentCodex, userConfig, "kata", legacyAgentContractHookSource, agenthook.Hook{Event: agenthook.EventSessionStart})
	subdirectory := filepath.Join(repo, "src")
	require.NoError(t, os.Mkdir(subdirectory, 0o700))
	t.Chdir(subdirectory)
	report := agentHooksStatusJSON(t, "codex")
	require.Equal(t, repo, report["workspace"].(map[string]any)["path"])
	harness := report["harnesses"].([]any)[0].(map[string]any)
	require.Equal(t, true, harness["duplicate"])
	require.Equal(t, true, harness["overlap"])
	// An explicit workspace denotes exactly that directory, even within a repo.
	report = agentHooksStatusJSON(t, "codex", "--workspace", subdirectory)
	require.Equal(t, subdirectory, report["workspace"].(map[string]any)["path"])
	require.Equal(t, false, report["harnesses"].([]any)[0].(map[string]any)["duplicate"])
}

func TestAgentHooksStatusReadsCommittedGuidanceFromAliasedWorkspace(t *testing.T) {
	repo := t.TempDir()
	clitest.RunGit(t, repo, "init", "-q")
	clitest.RunGit(t, repo, "config", "user.name", "Example Actor")
	clitest.RunGit(t, repo, "config", "user.email", "actor@example.invalid")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte(agentguide.BlockBegin+"\nfixture\n"+agentguide.BlockEnd), 0o600))
	clitest.RunGit(t, repo, "add", "AGENTS.md")
	clitest.RunGit(t, repo, "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")

	alias := filepath.Join(t.TempDir(), "workspace-alias")
	require.NoError(t, os.Symlink(repo, alias))

	got, err := readCommittedGuidance(t.Context(), alias)
	require.NoError(t, err)
	require.Equal(t, []string{"AGENTS.md"}, got)
}

// Status only reports what the repository already has. Git must not fetch a
// missing object, because the repository's configuration names the command.
func TestAgentHooksStatusDoesNotFetchMissingGuidance(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fixture's transport command is a POSIX shell line")
	}
	base := t.TempDir()
	source, partial, marker := filepath.Join(base, "source"), filepath.Join(base, "partial"), filepath.Join(base, "fetched")
	require.NoError(t, os.Mkdir(source, 0o700))
	clitest.RunGit(t, source, "init", "-q")
	clitest.RunGit(t, source, "config", "uploadpack.allowFilter", "true")
	// Different contents, so that each file is an object of its own.
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		require.NoError(t, os.WriteFile(filepath.Join(source, name), []byte(agentguide.BlockBegin+"\n"+name+"\n"), 0o600))
	}
	clitest.RunGit(t, source, "add", "AGENTS.md", "CLAUDE.md")
	clitest.RunGit(t, source, "-c", "user.name=Example Actor", "-c", "user.email=actor@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	clitest.RunGit(t, base, "clone", "-q", "--no-checkout", "--filter=blob:none", "file://"+source, partial)
	clitest.RunGit(t, partial, "config", "remote.origin.uploadpack", "touch '"+marker+"'; git-upload-pack")

	got, err := readCommittedGuidance(t.Context(), partial)
	require.ErrorContains(t, err, "AGENTS.md")
	require.ErrorContains(t, err, "CLAUDE.md")
	require.Empty(t, got)
	require.NoFileExists(t, marker)

	// Either file counts on its own once the repository holds it.
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		clone := filepath.Join(base, "partial-"+name)
		clitest.RunGit(t, base, "clone", "-q", "--no-checkout", "--filter=blob:none", "file://"+source, clone)
		clitest.RunGit(t, clone, "checkout", "-q", "HEAD", "--", name)
		report := collectAgentHookWorkspaceStatus(t.Context(), clone)
		require.Equal(t, []string{name}, report.Workspace.CommittedGuidance)
		require.Len(t, report.Warnings, 1)
		require.Contains(t, report.Warnings[0], "read committed")
	}
}
