package setupcmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The generated adapter is exercised in Node against an omp-shaped host: scope
// selection, subagent exclusion, prompt injection, and attention start/end.
func TestOmpNativeGeneratedExecution(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is required for native omp execution fixture")
	}
	isolateAgentHookHomes(t)
	opts := nativeAgentHookOptions{Agent: "omp", Scope: "project", Dir: t.TempDir(), Executable: "/example path/kata '$;`", Contract: true, Attention: true, Source: "contract '$;`.txt", SourceSet: true}
	project, err := planOmpAgentHooks(opts, false)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(opts.Dir, ".omp", "extensions", "kata-omp.js"), project.Path)
	path := filepath.Join(t.TempDir(), "project.mjs")
	require.NoError(t, os.WriteFile(path, project.Changes[0].Content, 0600))
	opts.Scope = "user"
	opts.Source = "user.txt"
	user, err := planOmpAgentHooks(opts, false)
	require.NoError(t, err)
	userPath := filepath.Join(filepath.Dir(path), "user.mjs")
	require.NoError(t, os.WriteFile(userPath, user.Changes[0].Content, 0600))
	command := exec.CommandContext(t.Context(), node, "testdata/agent-hooks/omp.mjs", path, userPath, opts.Dir) //nolint:gosec // G204: fixed fixture executes generated adapters in a temporary directory.
	command.Env = append(os.Environ(), "KATA_REF=issue-ref", "KATA_INBOX_USER=actor/teammate", "KATA_ATTENTION_HOST=")
	output, err := command.CombinedOutput()
	require.NoError(t, err, "native omp execution:\n%s", output)
	require.Contains(t, string(output), "omp native fixture passed")
}

// omp resolves its agent directory from profiles and PI_CODING_AGENT_DIR; a
// directory shared with Pi keeps both adapters because their files differ.
func TestOmpNativeUserRootsShareDirectoryWithPi(t *testing.T) {
	home := isolateAgentHookHomes(t)
	opts := nativeAgentHookOptions{Agent: "omp", Scope: "user", Home: home, Executable: "kata", Contract: true, Attention: true}
	plan, err := planOmpAgentHooks(opts, false)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, ".omp", "agent", "extensions", "kata-omp.js"), plan.Path)

	t.Setenv("OMP_PROFILE", "work")
	plan, err = planOmpAgentHooks(opts, false)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, ".omp", "profiles", "work", "agent", "extensions", "kata-omp.js"), plan.Path)
	t.Setenv("OMP_PROFILE", "")

	shared := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", shared)
	for _, harness := range []string{"pi", "omp"} {
		_, err := runHookSetup(t, "install", harness, "--executable", os.Args[0])
		require.NoError(t, err)
	}
	piData, err := os.ReadFile(filepath.Join(shared, "extensions", "kata.js")) //nolint:gosec // G304: generated adapter in TempDir.
	require.NoError(t, err)
	_, err = parsePiAgentHookMetadata(piData)
	require.NoError(t, err)
	ompData, err := os.ReadFile(filepath.Join(shared, "extensions", "kata-omp.js")) //nolint:gosec // G304: generated adapter in TempDir.
	require.NoError(t, err)
	meta, err := parseOmpAgentHookMetadata(ompData)
	require.NoError(t, err)
	require.True(t, meta.Contract)
	require.True(t, meta.Attention)

	_, err = runHookSetup(t, "uninstall", "omp")
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(shared, "extensions", "kata-omp.js"))
	require.FileExists(t, filepath.Join(shared, "extensions", "kata.js"))
}

func TestOmpNativePreservesAuthoredExtension(t *testing.T) {
	home := isolateAgentHookHomes(t)
	path := filepath.Join(home, ".omp", "agent", "extensions", "kata-omp.js")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	authored := []byte("export default function authored(omp) {}\n")
	require.NoError(t, os.WriteFile(path, authored, 0600))
	_, err := runHookSetup(t, "install", "omp", "--executable", os.Args[0])
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "authored or unrecognized adapter"), err.Error())
	after, err := os.ReadFile(path) //nolint:gosec // G304: authored fixture in TempDir.
	require.NoError(t, err)
	require.Equal(t, authored, after)
}

func TestOmpNativeRejectsRelativeAgentDir(t *testing.T) {
	home := isolateAgentHookHomes(t)
	t.Setenv("PI_CODING_AGENT_DIR", "relative-root")
	_, err := planOmpAgentHooks(nativeAgentHookOptions{Agent: "omp", Scope: "user", Home: home, Executable: "kata", Contract: true}, false)
	require.ErrorContains(t, err, "must resolve to an absolute path")
}
