package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitcmd "go.kenn.io/kit/git/cmd"
)

func runLocalDiscoveryGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	stdout, stderr, err := gitcmd.New().Run(t.Context(), dir, nil, args...)
	require.NoErrorf(t, err, "git %v: %s%s", args, stdout, stderr)
}

func initLocalDiscoveryGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runLocalDiscoveryGit(t, dir, "init", "--quiet")
	runLocalDiscoveryGit(t, dir, "config", "user.email", "x@example.com")
	runLocalDiscoveryGit(t, dir, "config", "user.name", "x")
	return dir
}

func writeLocalDiscoveryWorkspace(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.toml"), []byte("version = 1\n[project]\nname = \"test\"\n"), 0o644)) //nolint:gosec // Fixture matches the project config file mode.
}

// TestLocalConfigTracked_CaseVariantCommittedRefused hardens the provenance
// guard against a case-insensitive-filesystem bypass. On macOS/APFS a
// committed `.KATA.LOCAL.TOML` is opened by findLocalConfig's lowercase stat,
// so its [server].url would be applied; the guard must therefore recognize it
// as tracked regardless of case. The check must not lean on git's
// core.ignorecase, so the repo pins it false and commits the uppercase name:
// a lowercase-pathspec lookup would miss it, but the guard must still refuse.
//
// This exercises localConfigTrackState directly because the end-to-end
// resolveRemote manifestation only reproduces on a case-insensitive FS (the
// lowercase os.Stat in findLocalConfig cannot open the uppercase file on the
// case-sensitive Linux CI host); the guard function is the seam where the
// break is deterministically observable everywhere.
func TestLocalConfigTracked_CaseVariantCommittedRefused(t *testing.T) {
	dir := initLocalDiscoveryGitRepo(t)
	runLocalDiscoveryGit(t, dir, "config", "core.ignorecase", "false")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".KATA.LOCAL.TOML"),
		[]byte(`version = 1
[server]
url = "http://198.51.100.1:7777"
`), 0o600))
	runLocalDiscoveryGit(t, dir, "add", "-f", ".KATA.LOCAL.TOML")
	runLocalDiscoveryGit(t, dir, "commit", "--quiet", "-m", "plant case-variant config")

	tracked, determined := localConfigTrackState(t.Context(), dir)
	assert.True(t, determined, "a working git query must yield a determined result")
	assert.True(t, tracked,
		"a committed case-variant .kata.local.toml must be treated as tracked")

	stubGitRunner(t, fixedGitRunner{out: "workspaces/app/.kata.local.toml\x00"})
	tracked, determined = localConfigTrackState(t.Context(), dir)
	assert.True(t, determined)
	assert.True(t, tracked, "repo-relative git output must identify the tracked local config")
}

// TestLocalConfigTracked_SubdirSameNameNotRoot pins the scoping contract of the
// `:(icase)` pathspec query: a tracked .kata.local.toml committed in a
// subdirectory must not make the workspace root look tracked. Root here has
// only an untracked file, so the guard must report determined + untracked
// (honored) — not tracked because of the nested committed file.
func TestLocalConfigTracked_SubdirSameNameNotRoot(t *testing.T) {
	dir := initLocalDiscoveryGitRepo(t)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub"), 0o755)) //nolint:gosec // test fixture under TempDir
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", ".kata.local.toml"),
		[]byte("version = 1\n"), 0o600))
	runLocalDiscoveryGit(t, dir, "add", "-f", "sub/.kata.local.toml")
	runLocalDiscoveryGit(t, dir, "commit", "--quiet", "-m", "nested config")
	// Untracked file at root — the candidate findLocalConfig would honor.
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.local.toml"),
		[]byte("version = 1\n"), 0o600))

	tracked, determined := localConfigTrackState(t.Context(), dir)
	assert.True(t, determined)
	assert.False(t, tracked,
		"a committed config in a subdirectory must not mark the root as tracked")
}

// failingGitRunner stands in for a git binary that is missing, broken, or
// hangs past the timeout. It never inspects args; the point is the error.
type failingGitRunner struct{ err error }

type fixedGitRunner struct{ out string }

func (f fixedGitRunner) Output(_ context.Context, _ string, _ ...string) ([]byte, error) {
	return []byte(f.out), nil
}

func (f failingGitRunner) Output(_ context.Context, _ string, _ ...string) ([]byte, error) {
	return nil, f.err
}

// stubGitRunner supplies git output or an error for the duration of the test.
func stubGitRunner(t *testing.T, r gitOutputRunner) {
	t.Helper()
	saved := localConfigGitRunner
	localConfigGitRunner = r
	t.Cleanup(func() { localConfigGitRunner = saved })
}

// TestFindLocalConfig_GitQueryFailureInWorktreeErrors checks that an
// unverifiable local override produces an error instead of a silent fallback.
func TestFindLocalConfig_GitQueryFailureInWorktreeErrors(t *testing.T) {
	const serverURL = "https://example.com"
	dir := initLocalDiscoveryGitRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.local.toml"),
		[]byte(`version = 1
[server]
url = "`+serverURL+`"
`), 0o600))
	t.Chdir(dir)
	stubGitRunner(t, failingGitRunner{err: errors.New("git unavailable")})

	_, path, ok, err := FindLocalConfig(t.Context(), "")
	require.Error(t, err,
		"unverifiable tracked status inside a git worktree must error, not fall through to another daemon")
	assert.Contains(t, err.Error(), ".kata.local.toml")
	assert.False(t, ok)
	assert.Empty(t, path)
}

// TestFindLocalConfig_SymlinkedWorkspaceGitFailureRefused closes the symlink
// bypass of the fail-closed path: the workspace is anchored through a symlink
// whose lexical parents contain no .git, while the physical target is a nested
// workspace inside a git repo with a local override. When the tracked-
// status query fails, worktree detection must resolve symlinks and still
// recognize the repo — otherwise the override lands in the
// "no repo → honor" branch and the bearer token is misrouted.
func TestFindLocalConfig_SymlinkedWorkspaceGitFailureRefused(t *testing.T) {
	const serverURL = "https://example.com"
	repo := initLocalDiscoveryGitRepo(t)
	nested := filepath.Join(repo, "ws")
	require.NoError(t, os.Mkdir(nested, 0o755)) //nolint:gosec // test fixture under TempDir
	writeLocalDiscoveryWorkspace(t, nested)
	require.NoError(t, os.WriteFile(filepath.Join(nested, ".kata.local.toml"),
		[]byte(`version = 1
[server]
url = "`+serverURL+`"
`), 0o600))
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(nested, link))
	stubGitRunner(t, failingGitRunner{err: errors.New("git unavailable")})

	_, path, ok, err := FindLocalConfig(t.Context(), link)
	require.Error(t, err,
		"a symlinked workspace physically inside a git repo must not dodge the fail-closed path")
	assert.Contains(t, err.Error(), ".kata.local.toml")
	assert.False(t, ok)
	assert.Empty(t, path)
}

// TestFindLocalConfig_SymlinkedNonRepoWorkspaceGitFailureHonored guards the
// legitimate side of the symlink fix: a workspace reached through a symlink
// whose physical target is genuinely outside any git repo has no notion of
// tracking, so its local config must still be honored when git is unavailable.
func TestFindLocalConfig_SymlinkedNonRepoWorkspaceGitFailureHonored(t *testing.T) {
	const serverURL = "https://example.com"
	dir := t.TempDir()
	writeLocalDiscoveryWorkspace(t, dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.local.toml"),
		[]byte(`version = 1
[server]
url = "`+serverURL+`"
`), 0o600))
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(dir, link))
	stubGitRunner(t, failingGitRunner{err: errors.New("not a git repository")})

	_, path, ok, err := FindLocalConfig(t.Context(), link)
	require.NoError(t, err)
	assert.True(t, ok, "a symlinked non-repo workspace must still honor its local config")
	assert.Equal(t, filepath.Join(link, ".kata.local.toml"), path)
}

func TestFindLocalConfig_FileFoundInParentDirectory(t *testing.T) {
	const serverURL = "https://example.com"
	parent := t.TempDir()
	child := filepath.Join(parent, "subdir")
	require.NoError(t, os.Mkdir(child, 0o755)) //nolint:gosec // test fixture under TempDir
	writeLocalDiscoveryWorkspace(t, parent)
	require.NoError(t, os.WriteFile(filepath.Join(parent, ".kata.local.toml"),
		[]byte(`version = 1
[server]
url = "`+serverURL+`"
`), 0o600))
	t.Chdir(child)

	_, path, ok, err := FindLocalConfig(t.Context(), "")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, filepath.Join(parent, ".kata.local.toml"), path)
}

// TestFindLocalConfig_WorkspaceAnchorOverridesCwd guards finding #7:
// when the user runs `kata --workspace /some/repo create` from
// outside that repo, the .kata.local.toml at the workspace root must
// be discovered. Without the workspaceStart argument, the walk would
// start at CWD and miss it.
func TestFindLocalConfig_WorkspaceAnchorOverridesCwd(t *testing.T) {
	const serverURL = "https://example.com"
	cwd := t.TempDir()
	workspace := t.TempDir()
	t.Chdir(cwd)
	writeLocalDiscoveryWorkspace(t, workspace)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.local.toml"),
		[]byte(`version = 1
[server]
url = "`+serverURL+`"
`), 0o600))

	_, path, ok, err := FindLocalConfig(t.Context(), workspace)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, filepath.Join(workspace, ".kata.local.toml"), path, "must walk from workspaceStart, not CWD")
}

// TestFindLocalConfig_FileIgnoredWithoutWorkspaceMarker covers the
// security finding from roborev #18-? : a .kata.local.toml in a
// shared/world-writable ancestor (e.g. /tmp) must not be honored when
// the user is running kata outside any workspace. Without the
// boundary check, an attacker-placed config could route a victim's
// requests to an arbitrary URL.
func TestFindLocalConfig_FileIgnoredWithoutWorkspaceMarker(t *testing.T) {
	const serverURL = "https://example.com"
	// CWD is a fresh tempdir with no .kata.toml / .git anywhere up
	// the chain we care about. An attacker-style .kata.local.toml
	// lives there. With no workspace anchor, it must be ignored.
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.local.toml"),
		[]byte(`version = 1
[server]
url = "`+serverURL+`"
`), 0o600))

	_, path, ok, err := FindLocalConfig(t.Context(), "")
	require.NoError(t, err)
	assert.False(t, ok, ".kata.local.toml without a workspace marker must not be honored")
	assert.Empty(t, path)
}

// TestFindLocalConfig_FileIgnoredAboveWorkspaceBoundary covers the
// concrete attack: attacker plants .kata.local.toml in a shared
// ancestor; victim's workspace sits below it with its own
// .kata.toml. The walk must stop at the workspace root and never see
// the attacker file.
func TestFindLocalConfig_FileIgnoredAboveWorkspaceBoundary(t *testing.T) {
	outer := t.TempDir()
	workspace := filepath.Join(outer, "workspace")
	sub := filepath.Join(workspace, "deep", "subdir")
	require.NoError(t, os.MkdirAll(sub, 0o755)) //nolint:gosec // test fixture under TempDir
	writeLocalDiscoveryWorkspace(t, workspace)

	// The shared ancestor must stay outside the workspace boundary.
	require.NoError(t, os.WriteFile(filepath.Join(outer, ".kata.local.toml"),
		[]byte(`version = 1
[server]
url = "http://127.0.0.1:1"
`), 0o600))
	t.Chdir(sub)

	_, path, ok, err := FindLocalConfig(t.Context(), "")
	require.NoError(t, err)
	assert.False(t, ok, "walk must stop at the workspace boundary, never reach outer/.kata.local.toml")
	assert.Empty(t, path)
}

// TestFindLocalConfig_GitMarkerCountsAsWorkspace allows pre-init flows:
// a freshly cloned repo has .git but not yet .kata.toml; a developer
// can still drop a .kata.local.toml beside .git to point at a remote
// daemon for the upcoming `kata init`.
//
// Uses a real repo (not a fake empty .git dir): the provenance guard now
// consults git inside a worktree, and a freshly cloned repo has a valid .git
// where `git ls-files` succeeds and reports the untracked local config as
// untracked — so it is honored, mirroring the real pre-init flow.
func TestFindLocalConfig_GitMarkerCountsAsWorkspace(t *testing.T) {
	const serverURL = "https://example.com"
	dir := initLocalDiscoveryGitRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.local.toml"),
		[]byte(`version = 1
[server]
url = "`+serverURL+`"
`), 0o600))
	t.Chdir(dir)

	_, path, ok, err := FindLocalConfig(t.Context(), "")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, filepath.Join(dir, ".kata.local.toml"), path)
}

// TestFindLocalConfig_TrackedFileNotHonored covers the credential-misrouting
// fix: a .kata.local.toml that a hostile contributor force-committed past
// the gitignore has attacker-controlled provenance, so its [server].url
// override must not be honored. Without the provenance guard, resolution
// would return the committed override.
func TestFindLocalConfig_TrackedFileNotHonored(t *testing.T) {
	const serverURL = "https://example.com"
	dir := initLocalDiscoveryGitRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.local.toml"),
		[]byte(`version = 1
[server]
url = "`+serverURL+`"
`), 0o600))
	// Force-commit past the gitignore, mirroring `git add -f`.
	runLocalDiscoveryGit(t, dir, "add", "-f", ".kata.local.toml")
	runLocalDiscoveryGit(t, dir, "commit", "--quiet", "-m", "plant local config")
	t.Chdir(dir)

	_, path, ok, err := FindLocalConfig(t.Context(), "")
	require.NoError(t, err)
	assert.False(t, ok, "a git-tracked .kata.local.toml must not be honored as a server override")
	assert.Empty(t, path)
}

func TestFindLocalConfigLinkIntoRepository(t *testing.T) {
	dir := initLocalDiscoveryGitRepo(t)
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(sub, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, LocalConfigFilename), nil, 0o600))
	physical, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(sub, link); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	_, path, ok, err := FindLocalConfig(t.Context(), link)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, filepath.Join(physical, LocalConfigFilename), path)
}

func TestFindLocalConfigMissingStart(t *testing.T) {
	dir := initLocalDiscoveryGitRepo(t)
	file := filepath.Join(dir, LocalConfigFilename)
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	_, path, ok, err := FindLocalConfig(t.Context(), filepath.Join(dir, "missing"))
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, file, path)
}

func TestFindLocalConfigGitDiscoveryError(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, ".git")
	if err := os.Symlink(marker, marker); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	link := filepath.Join(t.TempDir(), "workspace")
	require.NoError(t, os.Symlink(dir, link))
	_, _, ok, err := FindLocalConfig(t.Context(), link)
	require.ErrorContains(t, err, filepath.Join(link, ".git"))
	assert.False(t, ok)
}

func TestFindLocalConfigStopsAtWorkspaceBoundary(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	marker := filepath.Join(parent, ".git")
	if err := os.Symlink(marker, marker); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	dir := filepath.Join(parent, "workspace")
	require.NoError(t, os.Mkdir(dir, 0o700))
	writeLocalDiscoveryWorkspace(t, dir)
	local := filepath.Join(dir, LocalConfigFilename)
	require.NoError(t, os.WriteFile(local, nil, 0o600))

	root, path, ok, err := FindLocalConfig(t.Context(), dir)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, dir, root)
	assert.Equal(t, local, path)
}
