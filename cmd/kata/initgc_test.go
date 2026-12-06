package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsLongRunningCommand(t *testing.T) {
	root := newRootCmd()

	for _, args := range [][]string{
		{"daemon", "start"},
		{"mcp", "serve"},
		{"tui"},
		{"connector", "serve"},
		{"wait"},
	} {
		cmd, _, err := root.Find(args)
		require.NoError(t, err, "args=%v", args)
		assert.True(t, isLongRunningCommand(cmd), "expected %q to restore GC", cmd.CommandPath())
	}

	for _, args := range [][]string{
		{"version"},
		{"list"},
		{"show"},
		{"daemon", "status"},
		{"events"},
		{"mcp", "status"},
		{"connector", "list"},
	} {
		cmd, _, err := root.Find(args)
		require.NoError(t, err, "args=%v", args)
		assert.False(t, isLongRunningCommand(cmd), "expected %q to stay on short-lived startup GC", cmd.CommandPath())
	}
}

func TestCLIStartupSkipsGCAndRespectsExplicitGOGC(t *testing.T) {
	name := "kata"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(t.TempDir(), name)
	build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, ".") //nolint:gosec // G204: builds cmd/kata into a test-owned temporary directory.
	out, err := build.CombinedOutput()
	require.NoError(t, err, "go build ./cmd/kata failed: %s", string(out))

	baseEnv := filterOutEnv(os.Environ(), "GOGC", "GOMEMLIMIT", "GODEBUG", "GOMAXPROCS")

	// With default GC env, a short CLI call should complete without running GC.
	defaultCmd := exec.CommandContext(t.Context(), bin, "version") //nolint:gosec // G204: runs the freshly built kata binary with fixed arguments.
	defaultCmd.Env = append(append([]string{}, baseEnv...), "GOMAXPROCS=4", "GODEBUG=gctrace=1")
	defaultOut, err := defaultCmd.CombinedOutput()
	require.NoError(t, err, "kata version failed: %s", string(defaultOut))
	assert.Zero(t, countGCLines(string(defaultOut)), "expected 0 GC cycles during kata version:\n%s", string(defaultOut))

	// With explicit GOGC=1, startup management must stay out of the way.
	explicitCmd := exec.CommandContext(t.Context(), bin, "version") //nolint:gosec // G204: runs the freshly built kata binary with fixed arguments.
	explicitCmd.Env = append(append([]string{}, baseEnv...), "GOMAXPROCS=4", "GOGC=1", "GODEBUG=gctrace=1")
	explicitOut, err := explicitCmd.CombinedOutput()
	require.NoError(t, err, "kata version with GOGC=1 failed: %s", string(explicitOut))
	assert.Positive(t, countGCLines(string(explicitOut)), "expected explicit GOGC=1 to trigger GC:\n%s", string(explicitOut))
}

func filterOutEnv(env []string, drop ...string) []string {
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		skip := false
		for _, name := range drop {
			if strings.EqualFold(key, name) {
				skip = true
				break
			}
		}
		if !skip {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

func countGCLines(output string) int {
	count := 0
	for line := range strings.SplitSeq(output, "\n") {
		if strings.HasPrefix(line, "gc ") {
			count++
		}
	}
	return count
}
