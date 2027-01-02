package setupcmd

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"go.kenn.io/kata/internal/agentguide"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/testenv"
)

func TestInit_HelpExplainsAgentSetupScopes(t *testing.T) {
	for _, args := range [][]string{
		{"init", "--help"},
		{"--agent", "init", "--help"},
		{"--json", "init", "--help"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			out := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), args...))
			for _, text := range []string{
				"--with-agents: committed guidance for everyone on the repo",
				"--with-hooks / --with-codex-hooks: this workspace's Claude Code / Codex hooks",
				"kata agent-hook install: discover configured agents and install contract plus available attention hooks",
				"If a user-level hook exists, --with-codex-hooks skips the workspace contract hook",
				"unless the workspace config is tracked",
			} {
				assert.Contains(t, out, text)
			}
		})
	}
}

func TestInit_FreshGitRepoBindsViaRemote(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	clitest.ResetFlags(t)
	cli.Flags.Mode = cli.OutputJSON

	ctx := t.Context()
	out, err := callInit(ctx, env.URL, dir, cli.CallInitOpts{})
	require.NoError(t, err)
	assert.Contains(t, out, `"name":"kata"`)
	assert.NotContains(t, out, `"identity":`)
	assert.FileExists(t, filepath.Join(dir, ".kata.toml"))
}

func TestInit_AddsLocalToGitignoreWhenAbsent(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	cli.Flags.Mode = cli.OutputJSON
	t.Cleanup(func() { cli.Flags.Mode = "" })

	_, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{})
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(dir, ".gitignore")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(content), ".kata.local.toml")
}

func TestInit_GitignoreIsIdempotent(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), //nolint:gosec // test fixture mirrors production .gitignore mode
		[]byte("node_modules/\n.kata.local.toml\n"), 0o644))

	cli.Flags.Mode = cli.OutputJSON
	t.Cleanup(func() { cli.Flags.Mode = "" })

	_, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{})
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(dir, ".gitignore")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	// Exactly one occurrence — no duplication on re-run.
	assert.Equal(t, 1, strings.Count(string(content), ".kata.local.toml"))
	assert.Contains(t, string(content), "node_modules/")
}

// TestInit_GitignoreLandsAtWorkspaceRoot exercises the nested-init case:
// when `kata init` runs from a subdirectory of the git workspace, the
// daemon writes .kata.toml at the git root and reports that root in
// workspace_root. The CLI must place .gitignore beside .kata.toml at
// the workspace root, not at the cwd subdirectory.
func TestInit_GitignoreLandsAtWorkspaceRoot(t *testing.T) {
	env := testenv.New(t)
	root := t.TempDir()
	clitest.RunGit(t, root, "init", "--quiet")
	clitest.RunGit(t, root, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	sub := filepath.Join(root, "internal", "tui")
	require.NoError(t, os.MkdirAll(sub, 0o755)) //nolint:gosec // test fixture under TempDir

	cli.Flags.Mode = cli.OutputJSON
	t.Cleanup(func() { cli.Flags.Mode = "" })

	_, err := callInit(t.Context(), env.URL, sub, cli.CallInitOpts{})
	require.NoError(t, err)

	// .kata.toml is written by the daemon at the git root, not the subdir.
	assert.FileExists(t, filepath.Join(root, ".kata.toml"))
	assert.NoFileExists(t, filepath.Join(sub, ".kata.toml"))

	// .gitignore must follow .kata.toml — at the git root.
	rootIgnore := filepath.Join(root, ".gitignore")
	assert.FileExists(t, rootIgnore)
	content, err := os.ReadFile(rootIgnore) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(content), ".kata.local.toml")

	// And nothing was written in the subdir.
	assert.NoFileExists(t, filepath.Join(sub, ".gitignore"))
}

const apiVersionBeforeLocalName = "0.132.0"

// fakeDaemon is a minimal stub of POST /api/v1/projects that records the
// last request body so tests can assert what the CLI actually sent. It
// returns a synthetic project response without ever touching the
// filesystem, mirroring how a daemon on another host would respond.
type fakeDaemon struct {
	mu      sync.Mutex
	lastReq map[string]any
	srv     *httptest.Server
	// apiVersion is the schema version health reports; empty means current.
	apiVersion  string
	onRequest   func()
	projectName string
}

func newFakeDaemon(t *testing.T) *fakeDaemon {
	t.Helper()
	f := &fakeDaemon{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "api_schema_version": cmp.Or(f.apiVersion, httpd.APISchemaVersion)})
	})
	mux.HandleFunc("/api/v1/projects", func(w http.ResponseWriter, r *http.Request) {
		bs, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(bs, &body)
		f.mu.Lock()
		f.lastReq = body
		f.mu.Unlock()
		if f.onRequest != nil {
			f.onRequest()
		}
		if f.apiVersion == apiVersionBeforeLocalName {
			if _, ok := body["name_candidates"]; ok {
				http.Error(w, `{"error":{"code":"validation","message":"unexpected property"}}`, http.StatusBadRequest)
				return
			}
		}
		name, _ := body["name"].(string)
		if alias, ok := body["alias"].(map[string]any); name == "" && ok && alias["kind"] == "git" {
			identity, _ := alias["identity"].(string)
			name = path.Base(identity)
		}
		if candidates, ok := body["name_candidates"].([]any); name == "" && ok && len(candidates) > 0 {
			name, _ = candidates[0].(string)
		}
		if f.projectName != "" {
			name = f.projectName
		}
		if name == "" {
			http.Error(w, `{"error":{"code":"validation","message":"name required"}}`, http.StatusBadRequest)
			return
		}
		resp := map[string]any{
			"project": map[string]any{
				"name": name,
			},
			"created": true,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeDaemon) request() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastReq
}

func TestInit_ExplicitWorkspaceBinding(t *testing.T) {
	root := filepath.Join(t.TempDir(), "my notes")
	require.NoError(t, os.Mkdir(root, 0o755)) //nolint:gosec // test fixture under TempDir
	clitest.RunGit(t, root, "init", "--quiet")
	sub := filepath.Join(root, "scratch")
	require.NoError(t, os.Mkdir(sub, 0o755)) //nolint:gosec // test fixture under TempDir
	binding := filepath.Join(root, ".kata.toml")
	original := []byte("version = 1\n\n[project]\nname = \"notes\"\n")
	require.NoError(t, os.WriteFile(binding, original, 0o644)) //nolint:gosec // test fixture matches production binding mode
	daemon := newFakeDaemon(t)

	err := executeInitSetup(t, daemon.srv.URL, "--project", "demo", "--workspace", sub)
	var ce *cli.Error
	require.ErrorAs(t, err, &ce)
	assert.Equal(t, "project_binding_conflict", ce.Code)
	assert.Equal(t, cli.ExitConflict, ce.ExitCode)
	assert.Contains(t, ce.Message, fmt.Sprintf("%q", binding))
	assert.Contains(t, ce.Hint, "set --workspace to its folder")
	assert.Nil(t, daemon.request())
	got, err := os.ReadFile(binding) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Equal(t, original, got)
	for _, path := range []string{filepath.Join(sub, ".kata.toml"), filepath.Join(root, ".gitignore"), filepath.Join(root, "AGENTS.md"), filepath.Join(sub, "AGENTS.md")} {
		assert.NoFileExists(t, path)
	}
}

func TestInit_ExplicitWorkspaceExistingBindingNoOp(t *testing.T) {
	root := t.TempDir()
	clitest.RunGit(t, root, "init", "--quiet")
	sub := filepath.Join(root, "scratch")
	require.NoError(t, os.Mkdir(sub, 0o755)) //nolint:gosec // test fixture under TempDir
	require.NoError(t, config.WriteProjectConfig(root, "notes"))
	binding := filepath.Join(root, ".kata.toml")
	ignore := filepath.Join(root, ".gitignore")
	require.NoError(t, os.WriteFile(ignore, []byte(".kata.local.toml\n"), 0o644)) //nolint:gosec // test fixture matches production .gitignore mode
	daemon := newFakeDaemon(t)
	changed := []byte("version = 1\n[project]\nname = \"notes\"\n")
	daemon.onRequest = func() {
		if err := os.WriteFile(binding, changed, 0o644); err != nil { //nolint:gosec // test fixture matches production binding mode
			t.Error(err)
		}
	}
	require.NoError(t, executeInitSetup(t, daemon.srv.URL, "--workspace", sub, "--project", "notes"))
	assert.Equal(t, "notes", daemon.request()["name"])
	got, err := os.ReadFile(binding) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Equal(t, changed, got)
	got, err = os.ReadFile(ignore) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Equal(t, ".kata.local.toml\n", string(got))
}

func TestInit_ExplicitWorkspaceReplaceEnclosingBinding(t *testing.T) {
	root := t.TempDir()
	clitest.RunGit(t, root, "init", "--quiet")
	sub := filepath.Join(root, "scratch")
	require.NoError(t, os.Mkdir(sub, 0o755)) //nolint:gosec // test fixture under TempDir
	require.NoError(t, config.WriteProjectConfig(root, "notes"))
	binding := filepath.Join(root, ".kata.toml")
	original, err := os.ReadFile(binding) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	ignore := filepath.Join(root, ".gitignore")
	require.NoError(t, os.WriteFile(ignore, []byte(".kata.local.toml\n"), 0o644)) //nolint:gosec // test fixture matches production .gitignore mode
	daemon := newFakeDaemon(t)

	err = executeInitSetup(t, daemon.srv.URL, "--workspace", sub, "--replace", "--project", "demo")
	var ce *cli.Error
	require.ErrorAs(t, err, &ce)
	assert.Equal(t, "project_binding_conflict", ce.Code)
	assert.Contains(t, ce.Message, fmt.Sprintf("%q", binding))
	assert.Nil(t, daemon.request())
	got, err := os.ReadFile(binding) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Equal(t, original, got)
}

func TestInit_ExplicitWorkspaceEnclosingWrites(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		missing string
	}{
		{name: "header", missing: "header"},
		{name: "ignore entry", missing: "ignore"},
		{name: "agents", args: []string{"--with-agents"}},
		{name: "hooks", args: []string{"--with-hooks"}},
		{name: "codex hooks", args: []string{"--with-codex-hooks"}},
		{name: "agent hooks", args: []string{"--agent-hooks=codex"}},
		{name: "legacy agent hooks", args: []string{"--with-agent-hooks=codex"}},
		{name: "reassign", args: []string{"--replace", "--reassign"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			clitest.RunGit(t, root, "init", "--quiet")
			sub := filepath.Join(root, "scratch")
			require.NoError(t, os.Mkdir(sub, 0o755)) //nolint:gosec // test fixture under TempDir
			require.NoError(t, config.WriteProjectConfig(root, "notes"))
			if tc.missing == "header" {
				require.NoError(t, os.WriteFile(filepath.Join(root, ".kata.toml"), []byte("version = 1\n[project]\nname = \"notes\"\n"), 0o644)) //nolint:gosec // test fixture matches production binding mode
			}
			if tc.missing != "ignore" {
				require.NoError(t, os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".kata.local.toml\n"), 0o644)) //nolint:gosec // test fixture matches production .gitignore mode
			}
			daemon := newFakeDaemon(t)
			err := executeInitSetup(t, daemon.srv.URL, append([]string{"--workspace", sub, "--project", "notes"}, tc.args...)...)
			var ce *cli.Error
			require.ErrorAs(t, err, &ce)
			assert.Equal(t, "project_binding_conflict", ce.Code)
			assert.Nil(t, daemon.request())
		})
	}
}

func TestInit_ExplicitWorkspaceRootBinding(t *testing.T) {
	workspace := filepath.Join(t.TempDir(), "my workspace")
	require.NoError(t, os.Mkdir(workspace, 0o755)) //nolint:gosec // test fixture under TempDir
	clitest.RunGit(t, workspace, "init", "--quiet")
	binding := filepath.Join(workspace, ".kata.toml")
	original := []byte("version = 1\n\n[project]\nname = \"notes\"\n")
	require.NoError(t, os.WriteFile(binding, original, 0o644)) //nolint:gosec // test fixture matches production binding mode
	daemon := newFakeDaemon(t)

	require.NoError(t, executeInitSetup(t, daemon.srv.URL, "--replace", "--workspace", workspace, "--project", "demo"))
	assert.Equal(t, "demo", daemon.request()["name"])
	got, err := os.ReadFile(binding) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(got), `name = "demo"`)
}

func TestInit_ExplicitWorkspaceSymlinkBinding(t *testing.T) {
	inWorkspace := func(_, workspace string) string { return filepath.Join(workspace, ".kata.toml") }
	outsideFile := func(base, _ string) string { return filepath.Join(base, "shared files", "notes.toml") }
	for _, tc := range []struct {
		name     string
		link     func(repo, workspace string) string
		target   func(base, repo string) string
		dangling bool
	}{
		{name: "ancestor binding", link: inWorkspace, target: func(_, repo string) string { return filepath.Join(repo, ".kata.toml") }},
		{name: "dangling outside file in git subdir", link: inWorkspace, target: outsideFile, dangling: true},
		{name: "dangling ancestor link", link: func(repo, _ string) string { return filepath.Join(repo, ".kata.toml") },
			target: func(_, repo string) string { return filepath.Join(repo, "shared files", "notes.toml") }, dangling: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			repo := filepath.Join(base, "my repo")
			workspace := filepath.Join(repo, "scratch")
			require.NoError(t, os.MkdirAll(workspace, 0o755)) //nolint:gosec // test fixture under TempDir
			clitest.RunGit(t, repo, "init", "--quiet")
			target := tc.target(base, repo)
			require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755)) //nolint:gosec // test fixture under TempDir
			original := []byte("version = 1\n\n[project]\nname = \"notes\"\n")
			if !tc.dangling {
				require.NoError(t, os.WriteFile(target, original, 0o644)) //nolint:gosec // test fixture matches production binding mode
			}
			if err := os.Symlink(target, tc.link(repo, workspace)); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			daemon := newFakeDaemon(t)

			err := executeInitSetup(t, daemon.srv.URL, "--replace", "--workspace", workspace, "--project", "demo")
			var ce *cli.Error
			require.ErrorAs(t, err, &ce)
			assert.Equal(t, "project_binding_conflict", ce.Code)
			resolvedDir, err := filepath.EvalSymlinks(filepath.Dir(target))
			require.NoError(t, err)
			assert.Contains(t, ce.Message, fmt.Sprintf("%q", filepath.Join(resolvedDir, filepath.Base(target))))
			assert.Contains(t, ce.Hint, "Replace this workspace's .kata.toml symlink")
			assert.Nil(t, daemon.request())
			if tc.dangling {
				assert.NoFileExists(t, target)
			} else {
				got, err := os.ReadFile(target) //nolint:gosec // test fixture under TempDir
				require.NoError(t, err)
				assert.Equal(t, original, got)
			}
			assert.NoFileExists(t, filepath.Join(filepath.Dir(target), ".gitignore"))
		})
	}
}

func TestInit_PlainInitRefusesBindingLinkOutsideWorkspace(t *testing.T) {
	for _, tc := range []struct {
		name string
		git  bool
		args []string
	}{
		{"repository", true, []string{"--project", "demo"}},
		{"folder", false, []string{"--project", "demo"}},
		{"folder without a project name", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			dir := filepath.Join(base, "workspace")
			require.NoError(t, os.Mkdir(dir, 0o755)) //nolint:gosec // test fixture under TempDir
			if tc.git {
				clitest.RunGit(t, dir, "init", "--quiet")
			}
			outside := filepath.Join(base, "notes.toml")
			if err := os.Symlink(outside, filepath.Join(dir, ".kata.toml")); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			t.Chdir(dir)
			daemon := newFakeDaemon(t)
			err := executeInitSetup(t, daemon.srv.URL, tc.args...)
			var ce *cli.Error
			require.ErrorAs(t, err, &ce)
			assert.Equal(t, "project_binding_conflict", ce.Code)
			assert.Nil(t, daemon.request())
			assert.NoFileExists(t, outside)
		})
	}
}

func TestInit_PlainInitFollowsBindingLinkInsideRepository(t *testing.T) {
	repo := t.TempDir()
	clitest.RunGit(t, repo, "init", "--quiet")
	shared := filepath.Join(repo, "shared.toml")
	require.NoError(t, os.WriteFile(shared, []byte("version = 1\n[project]\nname = \"notes\"\n"), 0o644)) //nolint:gosec // test fixture matches production binding mode
	nested := filepath.Join(repo, "app")
	require.NoError(t, os.Mkdir(nested, 0o755)) //nolint:gosec // test fixture under TempDir
	if err := os.Symlink(shared, filepath.Join(nested, ".kata.toml")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	t.Chdir(nested)
	daemon := newFakeDaemon(t)
	require.NoError(t, executeInitSetup(t, daemon.srv.URL, "--replace", "--project", "demo"))
	got, err := os.ReadFile(shared) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(got), `name = "demo"`)
}

func TestInit_BindingChangedDuringDaemonRequest(t *testing.T) {
	base := t.TempDir()
	workspace := filepath.Join(base, "workspace")
	require.NoError(t, os.Mkdir(workspace, 0o755)) //nolint:gosec // test fixture under TempDir
	binding := filepath.Join(workspace, ".kata.toml")
	original := []byte("version = 1\n\n[project]\nname = \"notes\"\n")
	require.NoError(t, os.WriteFile(binding, original, 0o644)) //nolint:gosec // test fixture matches production binding mode
	target := filepath.Join(base, "other.toml")
	require.NoError(t, os.WriteFile(target, original, 0o644)) //nolint:gosec // test fixture matches production binding mode
	daemon := newFakeDaemon(t)
	daemon.onRequest = func() {
		if err := os.Remove(binding); err != nil {
			t.Error(err)
			return
		}
		if err := os.Symlink(target, binding); err != nil {
			t.Error(err)
		}
	}
	err := executeInitSetup(t, daemon.srv.URL, "--workspace", workspace)
	var ce *cli.Error
	require.ErrorAs(t, err, &ce)
	assert.Equal(t, "project_binding_conflict", ce.Code)
	got, err := os.ReadFile(target) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Equal(t, original, got)
	assert.NoFileExists(t, filepath.Join(workspace, ".gitignore"))
}

func TestInit_ExplicitWorkspaceLocalSymlink(t *testing.T) {
	workspace := t.TempDir()
	target := filepath.Join(workspace, "notes.toml")
	require.NoError(t, os.WriteFile(target, []byte("version = 1\n[project]\nname = \"notes\"\n"), 0o644)) //nolint:gosec // test fixture matches production binding mode
	binding := filepath.Join(workspace, ".kata.toml")
	if err := os.Symlink(target, binding); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	daemon := newFakeDaemon(t)
	require.NoError(t, executeInitSetup(t, daemon.srv.URL, "--workspace", workspace, "--replace", "--project", "demo"))
	got, err := os.ReadFile(target) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(got), `name = "demo"`)
	info, err := os.Lstat(binding)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeSymlink)
}

// TestInit_RemoteClient_WritesGitignore confirms the .gitignore entry
// still lands beside .kata.toml in the client workspace, even though
// the daemon doesn't return workspace_root in path-free mode.
func TestInit_RemoteClient_WritesGitignore(t *testing.T) {
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	daemonStub := newFakeDaemon(t)

	cli.Flags.Mode = cli.OutputJSON
	t.Cleanup(func() { cli.Flags.Mode = "" })

	_, err := callInit(t.Context(), daemonStub.srv.URL, dir, cli.CallInitOpts{})
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(dir, ".gitignore")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(content), ".kata.local.toml")
}

// TestInit_RemoteClient_FromSubdir runs init from a subdirectory of
// the git workspace. .kata.toml must land at the git root, not the
// subdir, even though the daemon can't see either path.
func TestInit_RemoteClient_FromSubdir(t *testing.T) {
	root := t.TempDir()
	clitest.RunGit(t, root, "init", "--quiet")
	clitest.RunGit(t, root, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	sub := filepath.Join(root, "internal", "tui")
	require.NoError(t, os.MkdirAll(sub, 0o755)) //nolint:gosec // test fixture under TempDir

	daemonStub := newFakeDaemon(t)

	cli.Flags.Mode = cli.OutputJSON
	t.Cleanup(func() { cli.Flags.Mode = "" })

	_, err := callInit(t.Context(), daemonStub.srv.URL, sub, cli.CallInitOpts{})
	require.NoError(t, err)

	assert.FileExists(t, filepath.Join(root, ".kata.toml"))
	assert.NoFileExists(t, filepath.Join(sub, ".kata.toml"))
	assert.FileExists(t, filepath.Join(root, ".gitignore"))
	assert.NoFileExists(t, filepath.Join(sub, ".gitignore"))
}

// TestInit_RemoteClient_ConflictDetectedLocally asserts that a
// client-side .kata.toml conflict with --project (without --replace)
// fails before any daemon round-trip, so a remote daemon never sees a
// stale name. The error must also carry the structured
// "project_binding_conflict" code so --json consumers can branch on
// it (matching the daemon-side conflict envelope).
func TestInit_RemoteClient_ConflictDetectedLocally(t *testing.T) {
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.toml"), //nolint:gosec // test fixture matches production .kata.toml mode
		[]byte(`version = 1

[project]
identity = "github.com/wesm/kata"
name     = "kata"
`), 0o644))

	daemonStub := newFakeDaemon(t)

	cli.Flags.Mode = cli.OutputJSON
	t.Cleanup(func() { cli.Flags.Mode = "" })

	_, err := callInit(t.Context(), daemonStub.srv.URL, dir,
		cli.CallInitOpts{Project: "other"})
	require.Error(t, err)
	var ce *cli.Error
	require.ErrorAs(t, err, &ce)
	assert.Equal(t, cli.ExitConflict, ce.ExitCode)
	assert.Equal(t, "project_binding_conflict", ce.Code,
		"--json consumers branch on error.code; client-side conflict must match daemon shape")

	// The daemon must not have been called — conflict was caught client-side.
	assert.Nil(t, daemonStub.request())
}

// TestInit_RemoteClient_SendsAliasInfo verifies the CLI computes alias
// metadata locally and leaves naming a git remote to the daemon, so a daemon
// on another host can serve `kata init` without filesystem access to the
// client workspace. A daemon too old to pick a name gets the derived one.
func TestInit_RemoteClient_SendsAliasInfo(t *testing.T) {
	clitest.ResetFlags(t)
	cli.Flags.Mode = cli.OutputJSON
	initClone := func(apiVersion string) (string, map[string]any) {
		dir := t.TempDir()
		clitest.RunGit(t, dir, "init", "--quiet")
		clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")
		daemonStub := newFakeDaemon(t)
		daemonStub.apiVersion = apiVersion

		_, err := callInit(t.Context(), daemonStub.srv.URL, dir, cli.CallInitOpts{})

		require.NoError(t, err)
		return dir, daemonStub.request()
	}

	dir, req := initClone("")
	alias, ok := req["alias"].(map[string]any)
	require.True(t, ok, "request must include alias metadata when client has a git workspace; got: %v", req)
	assert.Equal(t, "github.com/wesm/kata", alias["identity"])
	assert.Equal(t, "git", alias["kind"])
	assert.NotContains(t, req, "name")
	assert.NotContains(t, req, "project_identity")
	assert.NotContains(t, req, "start_path", "remote init must not leak client filesystem path")
	// Client wrote .kata.toml itself — daemon never had FS access.
	assert.FileExists(t, filepath.Join(dir, ".kata.toml"))

	_, req = initClone("0.127.0")
	assert.Equal(t, "kata", req["name"])

	_, req = initClone(apiVersionBeforeLocalName)
	assert.NotContains(t, req, "name")
	assert.NotContains(t, req, "name_candidates")

	initLocal := func(version string) (string, *fakeDaemon) {
		dir := filepath.Join(t.TempDir(), "api")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		clitest.RunGit(t, dir, "init", "--quiet")
		stub := newFakeDaemon(t)
		stub.apiVersion = version
		stub.projectName = "chosen-local"
		return dir, stub
	}
	dir, stub := initLocal("")
	_, err := callInit(t.Context(), stub.srv.URL, dir, cli.CallInitOpts{})
	require.NoError(t, err)
	req = stub.request()
	alias, ok = req["alias"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "local", alias["kind"])
	candidates, ok := req["name_candidates"].([]any)
	require.True(t, ok)
	wantCandidates := config.LocalNameCandidates(dir)
	require.Len(t, candidates, len(wantCandidates))
	for i, name := range wantCandidates {
		assert.Equal(t, name, candidates[i])
	}
	assert.NotContains(t, req, "name")
	assert.NotContains(t, req, "start_path")
	cfg, err := config.ReadProjectConfig(dir)
	require.NoError(t, err)
	assert.Equal(t, "chosen-local", cfg.Project.Name)

	dir, stub = initLocal(apiVersionBeforeLocalName)
	_, err = callInit(t.Context(), stub.srv.URL, dir, cli.CallInitOpts{})
	var cliErr *cli.Error
	require.ErrorAs(t, err, &cliErr)
	assert.Equal(t, "daemon_api_too_old", cliErr.Code)
	assert.Contains(t, cliErr.Error(), cli.APIVersionInitNameFromLocalPath)
	assert.Nil(t, stub.request())
	assert.NoFileExists(t, filepath.Join(dir, ".kata.toml"))

	_, err = callInit(t.Context(), stub.srv.URL, dir, cli.CallInitOpts{Project: "chosen"})
	require.NoError(t, err)
	assert.Equal(t, "chosen", stub.request()["name"])
	assert.NotContains(t, stub.request(), "name_candidates")
	assert.FileExists(t, filepath.Join(dir, ".kata.toml"))
}

func TestInit_GitignoreAppendsToExisting(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), //nolint:gosec // test fixture mirrors production .gitignore mode
		[]byte("dist/\n"), 0o644))

	cli.Flags.Mode = cli.OutputJSON
	t.Cleanup(func() { cli.Flags.Mode = "" })

	_, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{})
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(dir, ".gitignore")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(content), "dist/")
	assert.Contains(t, string(content), ".kata.local.toml")
}

func TestInit_AgentOutputReportsProjectWorkspaceAndChanged(t *testing.T) {
	clitest.ResetFlags(t)
	cli.Flags.Mode = cli.OutputAgent
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")
	daemonStub := newFakeDaemon(t)

	out, err := callInit(t.Context(), daemonStub.srv.URL, dir, cli.CallInitOpts{})

	require.NoError(t, err)
	assert.Equal(t, "OK init project=kata workspace="+cli.AgentValue(dir)+" changed=true\n", out)
}

func TestInit_AgentOutputChangedWhenExistingProjectBindsFreshWorkspace(t *testing.T) {
	clitest.ResetFlags(t)
	cli.Flags.Mode = cli.OutputAgent
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "kata")
	require.NoError(t, err)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	out, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{})

	require.NoError(t, err)
	assert.Equal(t, "OK init project=kata workspace="+cli.AgentValue(dir)+" changed=true\n", out)
}

func TestInit_HumanOutputKeepsProjectCreatedSemanticsForFreshWorkspace(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "kata")
	require.NoError(t, err)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")
	// The setup hint names the agents on PATH that kata agent setup connects.
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	agents := t.TempDir()
	for _, name := range []string{"omp", "opencode"} {
		require.NoError(t, os.WriteFile(filepath.Join(agents, executableName(name)), []byte("fixture"), 0700)) //nolint:gosec // Executable fixture in a temporary directory.
	}
	t.Setenv("PATH", agents+string(os.PathListSeparator)+filepath.Dir(git))

	out, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{})

	require.NoError(t, err)
	assert.Equal(t, "bound project kata\nRun kata agent setup to connect oh-my-pi or OpenCode.\n", out)
}

func TestInit_AgentOutputChangedWhenOnlyGitignoreUpdated(t *testing.T) {
	clitest.ResetFlags(t)
	cli.Flags.Mode = cli.OutputAgent
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "kata")
	require.NoError(t, err)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.toml"), //nolint:gosec // test fixture matches production .kata.toml mode
		[]byte("# Read kata quickstart --format contract first.\n"+`version = 1

[project]
identity = "github.com/wesm/kata"
name     = "kata"
`), 0o644))

	out, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{})

	require.NoError(t, err)
	assert.Equal(t, "OK init project=kata workspace="+cli.AgentValue(dir)+" changed=true\n", out)
}

func TestInit_AddsHeaderToHeaderlessKataToml(t *testing.T) {
	clitest.ResetFlags(t)
	cli.Flags.Mode = cli.OutputAgent
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	original := "# Keep this comment.\nversion = 1\n\n[project]\nname = \"spoke-project\"\n"
	path := filepath.Join(dir, ".kata.toml")
	require.NoError(t, os.WriteFile(path, []byte(original), 0o644))                                         //nolint:gosec // test fixture matches production .kata.toml mode
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".kata.local.toml\n"), 0o644)) //nolint:gosec // test fixture under TempDir

	out, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{})
	require.NoError(t, err)
	content, err := os.ReadFile(path) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(content), "kata quickstart --format contract")
	assert.Contains(t, string(content), original)
	assert.Equal(t, "OK init project=spoke-project workspace="+cli.AgentValue(dir)+" changed=true\n", out)

	out, err = callInit(t.Context(), env.URL, dir, cli.CallInitOpts{})
	require.NoError(t, err)
	assert.Equal(t, "OK init project=spoke-project workspace="+cli.AgentValue(dir)+" changed=false\n", out)
}

func TestInit_HeaderWriteFailureWarns(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions don't block writes")
	}
	for _, mode := range []cli.OutputMode{cli.OutputHuman, cli.OutputAgent, cli.OutputJSON} {
		t.Run(string(mode), func(t *testing.T) {
			clitest.ResetFlags(t)
			cli.Flags.Mode = mode
			env := testenv.New(t)
			_, err := env.DB.CreateProject(t.Context(), "spoke-project")
			require.NoError(t, err)
			dir := t.TempDir()
			original := "version = 1\n[project]\nname = \"spoke-project\"\n"
			path := filepath.Join(dir, ".kata.toml")
			require.NoError(t, os.WriteFile(path, []byte(original), 0o644)) //nolint:gosec // test fixture matches committed binding mode
			require.NoError(t, os.Chmod(dir, 0o555))                        //nolint:gosec // read-only directory makes the header update fail
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })                  //nolint:gosec // restore test fixture permissions for cleanup
			var out string
			stderr := captureProcessStderr(t, func() {
				out, err = callInit(t.Context(), env.URL, dir, cli.CallInitOpts{WithAgents: true})
			})
			require.NoError(t, err)
			warning := stderr
			switch mode {
			case cli.OutputJSON:
				var body struct {
					Warning string `json:"agent_guidance_warning"`
				}
				require.NoError(t, json.Unmarshal([]byte(out), &body))
				warning = body.Warning
			case cli.OutputAgent:
				assert.Contains(t, out, "agent_guidance_warning=")
				warning = out
			}
			assert.Contains(t, warning, ".kata.toml")
			assert.Contains(t, warning, "AGENTS.md", "guidance setup must continue after the failed header update")
		})
	}
}

func TestInit_WithAgents_NonUTF8GuidanceFileWarnsAndLeavesUntouched(t *testing.T) {
	utf16BOM := []byte{0xff, 0xfe, '#', 0x00, ' ', 0x00, 'A', 0x00, '\n', 0x00}
	utf16NoBOM := []byte{'#', 0x00, ' ', 0x00, 'A', 0x00, '\n', 0x00}
	latin1 := []byte("caf\xe9\n")

	for _, tc := range []struct {
		name    string
		badFile string
		sibling string
		content []byte
	}{
		{name: "AGENTS.md UTF-16 BOM", badFile: "AGENTS.md", sibling: "CLAUDE.md", content: utf16BOM},
		{name: "AGENTS.md UTF-16 without BOM", badFile: "AGENTS.md", sibling: "CLAUDE.md", content: utf16NoBOM},
		{name: "CLAUDE.md Latin-1", badFile: "CLAUDE.md", sibling: "AGENTS.md", content: latin1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []cli.OutputMode{cli.OutputHuman, cli.OutputAgent, cli.OutputJSON} {
				t.Run(string(mode), func(t *testing.T) {
					clitest.ResetFlags(t)
					cli.Flags.Mode = mode
					env := testenv.New(t)
					dir := t.TempDir()
					badPath := filepath.Join(dir, tc.badFile)
					siblingPath := filepath.Join(dir, tc.sibling)
					require.NoError(t, os.WriteFile(badPath, tc.content, 0o644))                //nolint:gosec // test fixture under TempDir
					require.NoError(t, os.WriteFile(siblingPath, []byte("# Sibling\n"), 0o644)) //nolint:gosec // test fixture under TempDir

					var out string
					var err error
					stderr := captureProcessStderr(t, func() {
						out, err = callInit(t.Context(), env.URL, dir, cli.CallInitOpts{
							Project:    "spoke-project",
							WithAgents: true,
						})
					})
					require.NoError(t, err)

					gotBad, readErr := os.ReadFile(badPath) //nolint:gosec // test fixture under TempDir
					require.NoError(t, readErr)
					assert.Equal(t, tc.content, gotBad, "non-UTF-8 file must remain untouched")

					gotSibling, readErr := os.ReadFile(siblingPath) //nolint:gosec // test fixture under TempDir
					require.NoError(t, readErr)
					assert.Contains(t, string(gotSibling), "<!-- BEGIN KATA", "valid UTF-8 sibling must still be updated")

					warning := stderr
					switch mode {
					case cli.OutputJSON:
						var body struct {
							Warning string `json:"agent_guidance_warning"`
						}
						require.NoError(t, json.Unmarshal([]byte(out), &body))
						warning = body.Warning
					case cli.OutputAgent:
						assert.Contains(t, out, "agent_guidance_warning=")
						warning = out
					}
					assert.Contains(t, warning, tc.badFile)
					assert.Contains(t, warning, "not valid UTF-8; convert it to UTF-8 and try again")
				})
			}
		})
	}
}

func TestInit_AgentOutputQuotesProjectName(t *testing.T) {
	clitest.ResetFlags(t)
	cli.Flags.Mode = cli.OutputAgent
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")
	daemonStub := newFakeDaemon(t)

	out, err := callInit(t.Context(), daemonStub.srv.URL, dir, cli.CallInitOpts{Project: "two words"})

	require.NoError(t, err)
	assert.Equal(t, "OK init project=\"two words\" workspace="+cli.AgentValue(dir)+" changed=true\n", out)
}

func TestInit_MachineOutputSuppressesGitignoreWarning(t *testing.T) {
	tests := []struct {
		name      string
		configure func()
		wantOut   string
	}{
		{
			name: "agent",
			configure: func() {
				cli.Flags.Mode = cli.OutputAgent
			},
			wantOut: "OK init project=kata workspace=",
		},
		{
			name: "json",
			configure: func() {
				cli.Flags.Mode = cli.OutputJSON
			},
			wantOut: `"kata_api_version":1`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clitest.ResetFlags(t)
			dir := t.TempDir()
			clitest.RunGit(t, dir, "init", "--quiet")
			clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")
			require.NoError(t, os.Mkdir(filepath.Join(dir, ".gitignore"), 0o755)) //nolint:gosec // test fixture under TempDir
			daemonStub := newFakeDaemon(t)
			tt.configure()

			var out string
			var err error
			stderr := captureProcessStderr(t, func() {
				out, err = callInit(t.Context(), daemonStub.srv.URL, dir, cli.CallInitOpts{})
			})

			require.NoError(t, err)
			assert.Contains(t, out, tt.wantOut)
			assert.Empty(t, stderr)
		})
	}
}

func TestInit_WithAgents_WritesAgentsFileWhenAbsent(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	cli.Flags.Mode = cli.OutputJSON
	t.Cleanup(func() { cli.Flags.Mode = "" })

	_, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{WithAgents: true})
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(dir, "AGENTS.md")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(content), agentguide.BlockBegin+"\n"+agentguide.Contract+agentguide.BlockEnd,
		"the managed block must hold the contract the hooks inject, verbatim")
}

func TestInit_WithoutFlag_DoesNotWriteAgents(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	cli.Flags.Mode = cli.OutputJSON
	t.Cleanup(func() { cli.Flags.Mode = "" })

	_, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{})
	require.NoError(t, err)

	assert.NoFileExists(t, filepath.Join(dir, "AGENTS.md"))
}

func TestInit_WithAgents_Idempotent(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	cli.Flags.Mode = cli.OutputJSON
	t.Cleanup(func() { cli.Flags.Mode = "" })

	_, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{WithAgents: true})
	require.NoError(t, err)
	_, err = callInit(t.Context(), env.URL, dir, cli.CallInitOpts{WithAgents: true})
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(dir, "AGENTS.md")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	// Exactly one managed block — no duplication on re-run.
	assert.Equal(t, 1, strings.Count(string(content), agentguide.BlockBegin))
	assert.Equal(t, 1, strings.Count(string(content), agentguide.BlockEnd))
}

func TestInit_WithAgents_AppendsToExistingFile(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "AGENTS.md"), //nolint:gosec // test fixture under TempDir
		[]byte("# House rules\n\nRun the linter before committing.\n"), 0o644))

	cli.Flags.Mode = cli.OutputJSON
	t.Cleanup(func() { cli.Flags.Mode = "" })

	_, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{WithAgents: true})
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(dir, "AGENTS.md")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	// Pre-existing content is preserved and the managed block is appended.
	assert.Contains(t, string(content), "Run the linter before committing.")
	assert.Contains(t, string(content), agentguide.BlockBegin)
}

func TestInit_WithAgents_AppendsToExistingClaudeFile(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "CLAUDE.md"), //nolint:gosec // test fixture under TempDir
		[]byte("# Claude rules\n\nUse the project test helper.\n"), 0o644))

	cli.Flags.Mode = cli.OutputJSON
	t.Cleanup(func() { cli.Flags.Mode = "" })

	_, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{WithAgents: true})
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(dir, "CLAUDE.md")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(content), "Use the project test helper.")
	assert.Contains(t, string(content), agentguide.BlockBegin)
	assert.NoFileExists(t, filepath.Join(dir, "AGENTS.md"))
}

func TestInit_WithAgents_AppendsToBothAgentFilesWhenBothExist(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "AGENTS.md"), //nolint:gosec // test fixture under TempDir
		[]byte("# Agent rules\n\nRun `go test`.\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "CLAUDE.md"), //nolint:gosec // test fixture under TempDir
		[]byte("# Claude rules\n\nUse the project test helper.\n"), 0o644))

	cli.Flags.Mode = cli.OutputJSON
	t.Cleanup(func() { cli.Flags.Mode = "" })

	_, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{WithAgents: true})
	require.NoError(t, err)

	agents, err := os.ReadFile(filepath.Join(dir, "AGENTS.md")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	claude, err := os.ReadFile(filepath.Join(dir, "CLAUDE.md")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(agents), "Run `go test`.")
	assert.Contains(t, string(agents), agentguide.BlockBegin)
	assert.Contains(t, string(claude), "Use the project test helper.")
	assert.Contains(t, string(claude), agentguide.BlockBegin)
}

func TestInit_WithAgents_RefreshesStaleBlock(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")
	stale := agentguide.BlockBegin + "\nold kata guidance that should be replaced\n" + agentguide.BlockEnd + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "AGENTS.md"), //nolint:gosec // test fixture under TempDir
		[]byte("# House rules\n\n"+stale), 0o644))

	cli.Flags.Mode = cli.OutputJSON
	t.Cleanup(func() { cli.Flags.Mode = "" })

	_, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{WithAgents: true})
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(dir, "AGENTS.md")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.NotContains(t, string(content), "old kata guidance that should be replaced")
	assert.Contains(t, string(content), agentguide.Contract)
	assert.Contains(t, string(content), "# House rules", "content outside the markers must survive")
	assert.Equal(t, 1, strings.Count(string(content), agentguide.BlockBegin))
}

// oldAgentsBlockBody is the managed-block body kata shipped before the work.*
// conventions section was added. A repo initialized with an older kata carries
// this verbatim between the markers; re-running --with-agents must upgrade it in
// place. Kept as a literal so the refresh test does not tautologically rebuild
// the current body.
const oldAgentsBlockBody = "## kata issue tracker\n\n" +
	"This project uses [kata](https://github.com/kenn-io/kata) as its shared issue\n" +
	"ledger. Run `kata quickstart` at the start of each session for the full agent\n" +
	"contract. The short version:\n\n" +
	"- Search before creating: `kata search \"<keywords>\" --agent`.\n" +
	"- Prefer updating existing issues over duplicates (`kata comment`, `kata label add`, `kata edit`).\n" +
	"- Default to `--agent` for ordinary reads and mutations; use `--json` only when a script needs structured data.\n" +
	"- Close only verified work: `kata close <ref> --done --message \"<scope + verification>\" --commit <sha>`.\n" +
	"- If work is incomplete, label `needs-review` and comment what remains rather than closing.\n" +
	"- Never `kata delete` or `kata purge` without explicit user authorization.\n"

// TestInit_WithAgents_RefreshesPreWorkConventionsBlock is the upgrade path for a
// repo that ran init before the work.* section existed: the file already carries
// the marker-delimited block with the older body, and re-running --with-agents
// must add the work.* section while leaving content outside the markers intact.
func TestInit_WithAgents_RefreshesPreWorkConventionsBlock(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	stale := agentguide.BlockBegin + "\n" + oldAgentsBlockBody + agentguide.BlockEnd + "\n"
	fixture := "# House rules\n\nKeep this line.\n\n" + stale + "\n## Trailing section\n\nAlso keep this.\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "AGENTS.md"), //nolint:gosec // test fixture under TempDir
		[]byte(fixture), 0o644))

	cli.Flags.Mode = cli.OutputJSON
	t.Cleanup(func() { cli.Flags.Mode = "" })

	_, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{WithAgents: true})
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(dir, "AGENTS.md")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	got := string(content)
	assert.Contains(t, got, agentguide.Contract,
		"refresh must install the current intent workflow over an older block")
	assert.Contains(t, got, "# House rules", "content before the markers must survive")
	assert.Contains(t, got, "Keep this line.")
	assert.Contains(t, got, "## Trailing section", "content after the markers must survive")
	assert.Contains(t, got, "Also keep this.")
	assert.Equal(t, 1, strings.Count(got, agentguide.BlockBegin))
}

// beadsFixtureBlock is a stand-in for the integration block Beads writes into
// AGENTS.md/CLAUDE.md. kata matches on the begin-marker prefix and the end
// marker, so the trailing version/profile/hash here is representative.
const beadsFixtureBlock = "<!-- BEGIN BEADS INTEGRATION v:1 profile:minimal hash:deadbeef -->\n" +
	"## Beads issue tracker\n\nRun `bd quickstart`.\n" +
	"<!-- END BEADS INTEGRATION -->\n"

const beadsCodexFixture = "<!-- BEGIN BEADS CODEX SETUP: generated by bd setup codex -->\n" +
	"Use `bd` for all task tracking.\n<!-- END BEADS CODEX SETUP -->\n"

func TestStripBeadsBlocks(t *testing.T) {
	for _, tc := range []struct{ name, block string }{
		{"integration", beadsFixtureBlock},
		{"codex", beadsCodexFixture},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opener, _, _ := strings.Cut(tc.block, "\n")
			_, closer, _ := strings.Cut(strings.TrimSpace(tc.block), "<!-- END")
			example := "Use `" + opener + "` and `<!-- END" + closer + "`.\n"
			assert.Equal(t, example, stripBeadsBlocks(example+tc.block))
			assert.Empty(t, stripBeadsBlocks(opener+"\n"+example+tc.block[len(opener):]))
			keep := opener + "\nKeep these instructions.\n"
			assert.Equal(t, keep, stripBeadsBlocks(keep+tc.block))
			assert.Equal(t, "Between blocks.\n\nAfter blocks.\n",
				stripBeadsBlocks(tc.block+"Between blocks.\n"+tc.block+"After blocks.\n"))
			closer = "<!-- END" + closer
			for _, notes := range []string{
				strings.TrimSuffix(opener, " -->") + "\nMy rules.\n" + closer + "\n",
				opener + "\nMy rules.\n" + closer + " is how Beads ends its block.\n",
			} {
				assert.Equal(t, notes, stripBeadsBlocks(notes))
			}
			crlf := strings.ReplaceAll("Before.\n\n"+tc.block+"\nAfter.\n", "\n", "\r\n")
			assert.Equal(t, "Before.\n\nAfter.\r\n", stripBeadsBlocks(crlf))
		})
	}
}

func TestInit_WithAgents_BeadsCodexOnly(t *testing.T) {
	block, err := agentguide.ManagedBlock("cli")
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "AGENTS.md")
	require.NoError(t, os.WriteFile(path, []byte(beadsCodexFixture+"Keep subdirectory.\n"), 0o600))
	stderr := captureProcessStderr(t, func() {
		_, err := applyAgentGuidanceFile(path, true, block)
		require.NoError(t, err)
	})
	proposed, err := os.ReadFile(path + agentsProposalSuffix) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(proposed), block)
	assert.Contains(t, string(proposed), "Keep subdirectory.")
	assert.NotContains(t, string(proposed), "BEADS CODEX SETUP")
	assert.NotContains(t, stderr, "still mentions")
}

// When AGENTS.md still carries a beads block, kata must not edit it in place.
// It leaves the original byte-for-byte and writes a .kata-proposed sidecar with
// the beads block removed and kata's block added, and warns where to find it.
func TestInit_WithAgents_BeadsBlockInAgents_WritesSidecar(t *testing.T) {
	for _, mode := range []cli.OutputMode{cli.OutputHuman, cli.OutputAgent, cli.OutputJSON} {
		t.Run(string(mode), func(t *testing.T) {
			clitest.ResetFlags(t)
			cli.Flags.Mode = mode
			env := testenv.New(t)
			dir := t.TempDir()
			clitest.RunGit(t, dir, "init", "--quiet")
			clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

			original := "# Agent guidance\n\n" + beadsFixtureBlock + "\nLegacy notes. Run `bd prime`.\n\n" +
				beadsCodexFixture + "\nbd ready\n"
			agentsPath := filepath.Join(dir, "AGENTS.md")
			require.NoError(t, os.WriteFile(agentsPath, []byte(original), 0o644)) //nolint:gosec // test fixture under TempDir

			var callErr error
			stderr := captureProcessStderr(t, func() {
				_, callErr = callInit(t.Context(), env.URL, dir, cli.CallInitOpts{WithAgents: true})
			})
			require.NoError(t, callErr)

			// Original is untouched.
			got, err := os.ReadFile(agentsPath) //nolint:gosec // test fixture under TempDir
			require.NoError(t, err)
			assert.Equal(t, original, string(got), "AGENTS.md with a beads block must be left untouched")

			// Sidecar carries kata's block, drops the beads block, keeps other content.
			sidecar := agentsPath + agentsProposalSuffix
			proposed, err := os.ReadFile(sidecar) //nolint:gosec // test fixture under TempDir
			require.NoError(t, err)
			assert.Contains(t, string(proposed), "Legacy notes.")
			assert.Contains(t, string(proposed), agentguide.BlockBegin)
			assert.Contains(t, string(proposed), agentguide.Contract)
			assert.NotContains(t, string(proposed), beadsBlockBeginPrefix)
			assert.NotContains(t, string(proposed), beadsBlockEnd)

			// The user is told what to do.
			assert.Contains(t, stderr, "Beads block")
			assert.Contains(t, stderr, filepath.Base(sidecar))
			assert.NotContains(t, string(proposed), "BEADS CODEX SETUP")
			assert.NotContains(t, string(proposed), "for all task tracking")
			assert.Contains(t, string(proposed), "Legacy notes. Run `bd prime`.\n\nbd ready")
			assert.Contains(t, stderr, "still mentions `bd` on lines 3 to 5")
		})
	}
}

// The adopt hint must name paths that resolve from the caller's working
// directory. Run from the workspace root, paths collapse to clean base names;
// run from a subdirectory (or with --workspace pointing elsewhere), a bare base
// name would target the wrong directory, so the hint spells out absolute paths.
func TestBeadsConflictMessage_PathsResolveFromCwd(t *testing.T) {
	sidecar := "/repo/AGENTS.md" + agentsProposalSuffix

	fromRoot := beadsConflictMessage("/repo", "/repo/AGENTS.md", sidecar)
	assert.Contains(t, fromRoot, "AGENTS.md still contains a Beads block")
	assert.Contains(t, fromRoot, "mv AGENTS.md"+agentsProposalSuffix+" AGENTS.md",
		"from the workspace root the mv command uses base names")

	fromSubdir := beadsConflictMessage("/repo/cmd/kata", "/repo/AGENTS.md", sidecar)
	assert.Contains(t, fromSubdir, "mv "+sidecar+" /repo/AGENTS.md",
		"outside the workspace root the mv command must use resolvable absolute paths")
	assert.NotContains(t, fromSubdir, "mv AGENTS.md"+agentsProposalSuffix+" AGENTS.md")
}

// A workspace path with spaces would, unquoted, parse as extra mv operands, so
// the adopt command must shell-quote both paths to stay copy-pasteable.
func TestBeadsConflictMessage_ShellQuotesMvOperands(t *testing.T) {
	original := "/Users/me/My Projects/app/AGENTS.md"
	sidecar := original + agentsProposalSuffix

	msg := beadsConflictMessage("/elsewhere", original, sidecar)
	assert.Contains(t, msg, "mv '"+sidecar+"' '"+original+"'",
		"mv operands must be single-quoted when the path contains spaces")
}

// A real (non-symlink) CLAUDE.md that still carries a beads block gets the same
// sidecar treatment as AGENTS.md.
func TestInit_WithAgents_BeadsBlockInClaude_WritesSidecar(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	claude := "# Claude guidance\n\n" + beadsFixtureBlock
	claudePath := filepath.Join(dir, "CLAUDE.md")
	require.NoError(t, os.WriteFile(claudePath, []byte(claude), 0o644)) //nolint:gosec // test fixture under TempDir

	_, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{WithAgents: true})
	require.NoError(t, err)

	// CLAUDE.md itself is untouched.
	got, err := os.ReadFile(claudePath) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Equal(t, claude, string(got), "CLAUDE.md with a beads block must be left untouched")

	proposed, err := os.ReadFile(claudePath + agentsProposalSuffix) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(proposed), "# Claude guidance")
	assert.Contains(t, string(proposed), agentguide.BlockBegin)
	assert.NotContains(t, string(proposed), beadsBlockBeginPrefix)

	// CLAUDE.md is the only real guidance file here, so kata does not create
	// AGENTS.md on the side.
	assert.NoFileExists(t, filepath.Join(dir, "AGENTS.md"))
}

// kata's own convention symlinks CLAUDE.md at AGENTS.md. A symlinked CLAUDE.md
// must never be rewritten or shadowed by a sidecar, even if it resolves to
// content with a beads block.
func TestInit_WithAgents_ClaudeSymlink_Skipped(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	// AGENTS.md holds a beads block; CLAUDE.md points at it.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "AGENTS.md"), //nolint:gosec // test fixture under TempDir
		[]byte("# Agent guidance\n\n"+beadsFixtureBlock), 0o644))
	require.NoError(t, os.Symlink("AGENTS.md", filepath.Join(dir, "CLAUDE.md")))

	_, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{WithAgents: true})
	require.NoError(t, err)

	// No sidecar for the symlink, and the symlink itself is preserved.
	assert.NoFileExists(t, filepath.Join(dir, "CLAUDE.md"+agentsProposalSuffix))
	fi, err := os.Lstat(filepath.Join(dir, "CLAUDE.md"))
	require.NoError(t, err)
	assert.NotZero(t, fi.Mode()&os.ModeSymlink, "CLAUDE.md must remain a symlink")
}

// A hostile repo must not redirect kata's sidecar write through a pre-planted
// symlink to clobber a file outside the workspace.
func TestInit_WithAgents_SidecarSymlinkNotFollowed(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	victim := filepath.Join(t.TempDir(), "victim.txt")
	require.NoError(t, os.WriteFile(victim, []byte("precious\n"), 0o644)) //nolint:gosec // test fixture under TempDir

	agentsPath := filepath.Join(dir, "AGENTS.md")
	require.NoError(t, os.WriteFile(agentsPath, //nolint:gosec // test fixture under TempDir
		[]byte("# Agent guidance\n\n"+beadsFixtureBlock), 0o644))
	// Attacker pre-plants the sidecar path as a symlink at the victim file.
	require.NoError(t, os.Symlink(victim, agentsPath+agentsProposalSuffix))

	_, _ = callInit(t.Context(), env.URL, dir, cli.CallInitOpts{WithAgents: true})

	got, err := os.ReadFile(victim) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Equal(t, "precious\n", string(got),
		"kata must not write through a pre-planted sidecar symlink")
}

// kata must not write through a symlinked AGENTS.md, which a hostile repo could
// point at a victim file to have init overwrite it.
func TestInit_WithAgents_AgentsSymlinkNotFollowed(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	victim := filepath.Join(t.TempDir(), "victim.txt")
	require.NoError(t, os.WriteFile(victim, []byte("precious\n"), 0o644)) //nolint:gosec // test fixture under TempDir
	require.NoError(t, os.Symlink(victim, filepath.Join(dir, "AGENTS.md")))

	_, _ = callInit(t.Context(), env.URL, dir, cli.CallInitOpts{WithAgents: true})

	got, err := os.ReadFile(victim) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Equal(t, "precious\n", string(got),
		"kata must not write through a symlinked AGENTS.md")
}

// A symlinked AGENTS.md whose target carries a beads block must not be migrated:
// following it would copy the outside file's content into AGENTS.md.kata-proposed
// inside the repo.
func TestInit_WithAgents_AgentsBeadsSymlinkNotMigrated(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	// An outside file that happens to carry a beads block; a hostile repo points
	// AGENTS.md at it to coax kata into copying its content into the workspace.
	secret := filepath.Join(t.TempDir(), "secret.md")
	body := "# secrets\n\n" + beadsFixtureBlock
	require.NoError(t, os.WriteFile(secret, []byte(body), 0o644)) //nolint:gosec // test fixture under TempDir
	require.NoError(t, os.Symlink(secret, filepath.Join(dir, "AGENTS.md")))

	_, _ = callInit(t.Context(), env.URL, dir, cli.CallInitOpts{WithAgents: true})

	// kata must not copy the outside file into a sidecar in the repo.
	assert.NoFileExists(t, filepath.Join(dir, "AGENTS.md"+agentsProposalSuffix))
	got, err := os.ReadFile(secret) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Equal(t, body, string(got), "the symlink target must be left untouched")
}

func captureProcessStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	// A pipe drained only after fn returns can fill while fn prints a warning.
	// Use a fixture file so capture cannot block on the platform's pipe capacity.
	w, err := os.CreateTemp(t.TempDir(), "stderr")
	require.NoError(t, err)
	os.Stderr = w
	defer func() {
		os.Stderr = old
		_ = w.Close()
	}()

	fn()

	_, err = w.Seek(0, io.SeekStart)
	require.NoError(t, err)
	data, err := io.ReadAll(w)
	require.NoError(t, err)
	return string(data)
}

func TestRewriteGuidanceFileKeepsFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "AGENTS.md")
	require.NoError(t, os.WriteFile(path, []byte("old\n"), 0o600))
	require.NoError(t, os.Chmod(path, 0o640)) //nolint:gosec // exercise preservation of a non-default mode

	require.NoError(t, rewriteGuidanceFile(path, []byte("new\n")))

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())
	got, err := os.ReadFile(path) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Equal(t, "new\n", string(got))
}

func TestInit_SameRepoNameOnAnotherRemoteWritesLongerName(t *testing.T) {
	env := testenv.New(t)
	clitest.ResetFlags(t)
	cli.Flags.Mode = cli.OutputJSON

	initClone := func(originURL string) string {
		dir := t.TempDir()
		clitest.RunGit(t, dir, "init", "--quiet")
		clitest.RunGit(t, dir, "remote", "add", "origin", originURL)
		_, err := callInit(t.Context(), env.URL, dir, cli.CallInitOpts{})
		require.NoError(t, err)
		cfg, err := config.ReadProjectConfig(dir)
		require.NoError(t, err)
		return cfg.Project.Name
	}

	personal := initClone("https://github.com/personal-co/api.git")
	work := initClone("https://github.com/work-co/api.git")
	assert.Equal(t, "api", personal)
	assert.Equal(t, "work-co-api", work)
}
