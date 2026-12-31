//go:build !windows

package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lintRepo is a small Go module in its own Git repository.
type lintRepo struct {
	dir    string
	script string
	env    []string
}

func newLintRepo(t *testing.T) lintRepo {
	t.Helper()
	script, err := filepath.Abs("lint-packages.sh")
	require.NoError(t, err)
	repo := lintRepo{dir: t.TempDir(), script: script}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") && !strings.HasPrefix(entry, "GOOS=") {
			repo.env = append(repo.env, entry)
		}
	}
	repo.env = append(repo.env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=tester", "GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=tester", "GIT_COMMITTER_EMAIL=tester@example.com")
	repo.write(t, "go.mod", "module example.com/spoke\n\ngo 1.27\n")
	repo.write(t, "root.go", "package spoke\n")
	repo.write(t, "changed/a.go", "package changed\n")
	repo.write(t, "untouched/a.go", "package untouched\n")
	repo.git(t, "init", "-q")
	repo.commit(t)
	return repo
}

func (r lintRepo) write(t *testing.T, name, content string) {
	t.Helper()
	path := filepath.Join(r.dir, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func (r lintRepo) git(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // fixed arguments in a test-owned repository
	cmd.Dir, cmd.Env = r.dir, r.env
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
}

func (r lintRepo) commit(t *testing.T) {
	t.Helper()
	r.git(t, "add", "-A")
	r.git(t, "commit", "-qm", "change")
}

func (r lintRepo) packages(t *testing.T, base, goos string) ([]string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "bash", r.script, base) //nolint:gosec // repository script and test-owned arguments
	cmd.Dir, cmd.Env = r.dir, append(r.env, "GOOS="+goos)
	output, err := cmd.Output()
	return strings.Fields(string(output)), err
}

func TestLintPackagesSelectsOnlyChangedPackages(t *testing.T) {
	repo := newLintRepo(t)
	repo.write(t, "changed/a.go", "package changed\n\nvar A int\n")
	repo.write(t, "changed/testdata/fixture.go", "package fixture\n")
	repo.write(t, "removed/a.go", "package removed\n")
	repo.commit(t)
	repo.write(t, "root.go", "package spoke\n\nvar Edited int\n")
	repo.write(t, "added/a.go", "package added\n")

	got, err := repo.packages(t, "HEAD^", "linux")
	require.NoError(t, err)
	assert.Equal(t, []string{"./.", "./added", "./changed", "./removed"}, got)

	repo.git(t, "rm", "-q", "removed/a.go")
	got, err = repo.packages(t, "HEAD", "linux")
	require.NoError(t, err)
	assert.Equal(t, []string{"./.", "./added"}, got, "a deleted package cannot be linted")
}

func TestLintPackagesFollowsTargetPlatform(t *testing.T) {
	repo := newLintRepo(t)
	repo.write(t, "platform/a_windows.go", "package platform\n")

	onLinux, err := repo.packages(t, "HEAD", "linux")
	require.NoError(t, err)
	assert.Empty(t, onLinux)
	onWindows, err := repo.packages(t, "HEAD", "windows")
	require.NoError(t, err)
	assert.Equal(t, []string{"./platform"}, onWindows)
}

func TestLintPackagesForSeveralPlatforms(t *testing.T) {
	t.Setenv("LINT_GOOS", "linux,windows")
	repo := newLintRepo(t)
	repo.write(t, "changed/a.go", "package changed\n\nvar A int\n")
	both, err := repo.packages(t, "HEAD", "linux")
	require.NoError(t, err)
	assert.Equal(t, []string{"./changed"}, both)

	repo.write(t, "platform/a_windows.go", "package platform\n")
	different, err := repo.packages(t, "HEAD", "linux")
	require.NoError(t, err)
	assert.Equal(t, []string{"./..."}, different, "no list of packages fits both")
}

func TestLintPackagesSelectsEverythingForLinterChanges(t *testing.T) {
	for _, name := range []string{"go.mod", ".golangci.yml", "Makefile", "mise.toml"} {
		t.Run(name, func(t *testing.T) {
			repo := newLintRepo(t)
			repo.write(t, "changed/a.go", "package changed\n\nvar A int\n")
			repo.write(t, name, "module example.com/spoke\n\ngo 1.27\n\n")
			got, err := repo.packages(t, "HEAD", "linux")
			require.NoError(t, err)
			assert.Equal(t, []string{"./..."}, got)
		})
	}
}

func TestLintPackagesSelectsEverythingWhenLinterConfigIsDeleted(t *testing.T) {
	repo := newLintRepo(t)
	repo.write(t, ".golangci.yml", "version: \"2\"\n")
	repo.commit(t)
	repo.git(t, "rm", "-q", ".golangci.yml")
	got, err := repo.packages(t, "HEAD", "linux")
	require.NoError(t, err)
	assert.Equal(t, []string{"./..."}, got)
}

func TestLintPackagesSelectsNothingWithoutGoChanges(t *testing.T) {
	repo := newLintRepo(t)
	repo.write(t, "README.md", "Example\n")
	got, err := repo.packages(t, "HEAD", "linux")
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestLintPackagesRejectsAnUnknownBase(t *testing.T) {
	repo := newLintRepo(t)
	for _, base := range []string{"", "missing-branch"} {
		got, err := repo.packages(t, base, "linux")
		require.Error(t, err, "an unknown base must not look like an empty change")
		assert.Empty(t, got)
	}
}
