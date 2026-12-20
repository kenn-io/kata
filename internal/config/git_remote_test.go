package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runTestGit(t, dir, "init", "-b", "main")
	runTestGit(t, dir, "config", "user.name", "Test User")
	runTestGit(t, dir, "config", "user.email", "test@example.com")
	return dir
}

func runTestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	out, err := gitRunner.Output(t.Context(), dir, args...)
	require.NoError(t, err, "git %v failed: %s", args, string(out))
}

func TestReadGitRemoteFromConfig_FastPaths(t *testing.T) {
	t.Run("prefers origin over earlier remote", func(t *testing.T) {
		dir := initTestGitRepo(t)
		runTestGit(t, dir, "remote", "add", "upstream", "https://example.org/org/upstream.git")
		runTestGit(t, dir, "remote", "add", "origin", "https://example.org/org/origin.git")

		got, ok, err := readGitRemoteFromConfig(dir, false)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "https://example.org/org/origin.git", got)

		viaGit, err := readGitRemoteViaGit(t.Context(), dir, false)
		require.NoError(t, err)
		assert.Equal(t, viaGit, got)
	})

	t.Run("picks lexicographically first remote when origin absent", func(t *testing.T) {
		dir := initTestGitRepo(t)
		runTestGit(t, dir, "remote", "add", "upstream", "https://example.org/org/upstream.git")
		runTestGit(t, dir, "remote", "add", "fork", "https://example.org/org/fork.git")

		got, ok, err := readGitRemoteFromConfig(dir, false)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "https://example.org/org/fork.git", got)

		viaGit, err := readGitRemoteViaGit(t.Context(), dir, false)
		require.NoError(t, err)
		assert.Equal(t, viaGit, got)
	})

	t.Run("handles repo with zero remotes without spawning git", func(t *testing.T) {
		dir := initTestGitRepo(t)

		got, ok, err := readGitRemoteFromConfig(dir, false)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Empty(t, got)
	})

	t.Run("handles linked worktree via gitdir and commondir", func(t *testing.T) {
		dir := initTestGitRepo(t)
		runTestGit(t, dir, "remote", "add", "origin", "https://example.org/org/worktree-repo.git")
		readme := filepath.Join(dir, "README.md")
		require.NoError(t, os.WriteFile(readme, []byte("hello\n"), 0o644)) //nolint:gosec // test fixture
		runTestGit(t, dir, "add", "README.md")
		runTestGit(t, dir, "commit", "-m", "initial")

		wtDir := filepath.Join(t.TempDir(), "wt")
		runTestGit(t, dir, "worktree", "add", "-b", "feature", wtDir)

		got, ok, err := readGitRemoteFromConfig(wtDir, false)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "https://example.org/org/worktree-repo.git", got)

		alias, err := ComputeAliasIdentity(t.Context(), DiscoveredPaths{GitRoot: wtDir})
		require.NoError(t, err)
		assert.Equal(t, AliasInfo{Identity: "example.org/org/worktree-repo", Kind: "git"}, alias)
	})

	t.Run("preserves origin when config starts with UTF-8 BOM", func(t *testing.T) {
		dir := initTestGitRepo(t)
		cfgPath := filepath.Join(dir, ".git", "config")
		bomConfig := append([]byte{0xef, 0xbb, 0xbf}, []byte("[remote \"origin\"]\n\turl = https://example.org/org/bom-repo.git\n")...)
		require.NoError(t, os.WriteFile(cfgPath, bomConfig, 0o600))

		viaGit, err := readGitRemoteViaGit(t.Context(), dir, false)
		require.NoError(t, err)
		assert.Equal(t, "https://example.org/org/bom-repo.git", viaGit)

		got, ok, err := readGitRemoteFromConfig(dir, false)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, viaGit, got)
	})
}

func TestReadGitRemoteFromConfig_FallbacksPreserveGitBehavior(t *testing.T) {
	t.Run("falls back on include section", func(t *testing.T) {
		dir := initTestGitRepo(t)
		extra := filepath.Join(t.TempDir(), "extra.gitconfig")
		require.NoError(t, os.WriteFile(extra, []byte("[remote \"origin\"]\n\turl = https://example.org/org/included.git\n"), 0o600))
		runTestGit(t, dir, "config", "include.path", filepath.ToSlash(extra))

		_, ok, err := readGitRemoteFromConfig(dir, false)
		require.NoError(t, err)
		assert.False(t, ok)

		got, err := readGitRemote(t.Context(), dir)
		require.NoError(t, err)
		assert.Equal(t, "https://example.org/org/included.git", got)
	})

	t.Run("falls back on url insteadOf rewrite", func(t *testing.T) {
		dir := initTestGitRepo(t)
		runTestGit(t, dir, "config", "url.https://example.org/org/.insteadOf", "ex:")
		runTestGit(t, dir, "remote", "add", "origin", "ex:rewritten.git")

		_, ok, err := readGitRemoteFromConfig(dir, false)
		require.NoError(t, err)
		assert.False(t, ok)

		got, err := readGitRemote(t.Context(), dir)
		require.NoError(t, err)
		assert.Equal(t, "https://example.org/org/rewritten.git", got)
	})

	t.Run("falls back on multi-url remote", func(t *testing.T) {
		dir := initTestGitRepo(t)
		runTestGit(t, dir, "remote", "add", "origin", "https://example.org/org/first.git")
		runTestGit(t, dir, "remote", "set-url", "--add", "origin", "https://example.org/org/second.git")

		_, ok, err := readGitRemoteFromConfig(dir, false)
		require.NoError(t, err)
		assert.False(t, ok)

		got, err := readGitRemote(t.Context(), dir)
		require.NoError(t, err)
		assert.Equal(t, "https://example.org/org/first.git", got)
	})

	t.Run("falls back when config.worktree exists", func(t *testing.T) {
		dir := initTestGitRepo(t)
		runTestGit(t, dir, "remote", "add", "origin", "https://example.org/org/base.git")
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "config.worktree"), []byte(""), 0o600))

		_, ok, err := readGitRemoteFromConfig(dir, false)
		require.NoError(t, err)
		assert.False(t, ok)

		got, err := readGitRemote(t.Context(), dir)
		require.NoError(t, err)
		assert.Equal(t, "https://example.org/org/base.git", got)
	})

	t.Run("falls back when remote has no url", func(t *testing.T) {
		dir := initTestGitRepo(t)
		cfgPath := filepath.Join(dir, ".git", "config")
		existing, err := os.ReadFile(cfgPath) //nolint:gosec // test fixture
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(cfgPath, append(existing, []byte("\n[remote \"origin\"]\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n")...), 0o600)) //nolint:gosec // G703: writes to test-owned temporary git config.

		_, ok, err := readGitRemoteFromConfig(dir, false)
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("falls back on incomplete .git directory", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(dir, ".git"), 0o755)) //nolint:gosec // test fixture

		_, ok, err := readGitRemoteFromConfig(dir, false)
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("falls back on line continuation and quoted values", func(t *testing.T) {
		_, ok, err := parseGitConfigRemote([]byte("[remote \"origin\"]\n\turl = https://example.org/\\\n\torg/repo.git\n"), false)
		require.NoError(t, err)
		assert.False(t, ok)

		_, ok, err = parseGitConfigRemote([]byte("[remote \"origin\"]\n\turl = \"https://example.org/org/repo.git\"\n"), false)
		require.NoError(t, err)
		assert.False(t, ok)
	})
}
