package setupcmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestPiChildDoesNotTakeOverLeadAttention(t *testing.T) {
	testPiChildAttention(t, "lead-ref", "lead-ref", "unix:///tmp/kata.sock", "unix:///tmp/kata.sock")
}

func TestPiChildWithDifferentRefTracksOwnIssue(t *testing.T) {
	testPiChildAttention(t, "lead-ref", "other-ref", "unix:///tmp/kata.sock", "unix:///tmp/kata.sock")
}

// The workspace chooses the project for a bare ref, so a child elsewhere may
// track another issue on the same daemon.
func TestPiChildInDifferentDirectoryTracksOwnIssue(t *testing.T) {
	testPiChildAttention(t, "lead-ref", "lead-ref", "unix:///tmp/kata.sock", "unix:///tmp/kata.sock", "nested")
}

// The child's environment or workspace config can select another daemon
// without KATA_SERVER, for example through KATA_HOME.
func TestPiChildOnDifferentDaemonTracksOwnIssue(t *testing.T) {
	testPiChildAttention(t, "lead-ref", "lead-ref", "unix:///tmp/lead.sock", "unix:///tmp/child.sock")
}

func TestPiChildWithUnknownDaemonTracksOwnIssue(t *testing.T) {
	testPiChildAttention(t, "lead-ref", "lead-ref", "unix:///tmp/kata.sock", "")
}

func testPiChildAttention(t *testing.T, leadRef, childRef, leadDaemon, childDaemon string, childSubdir ...string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is required for the attention host fixture")
	}
	opts := piTestOptions(t)
	opts.Attention = true
	plan, err := planPiAgentHooks(opts, false)
	if err != nil {
		t.Fatal(err)
	}
	extension := filepath.Join(t.TempDir(), "pi.mjs")
	if err := os.WriteFile(extension, plan.Changes[0].Content, 0600); err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(t.Context(), node, append([]string{"testdata/agent-hooks/pi-child.mjs", extension, opts.Dir, leadRef, childRef, leadDaemon, childDaemon}, childSubdir...)...) //nolint:gosec // G204: fixed fixture executes a generated adapter in temporary directories.
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("Pi child attention: %v\n%s", err, output)
	}
}
