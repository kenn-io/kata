package commands

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/agentguide"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/pkg/client/generated"
)

// TestE2E_InitWithAgents_ThenBeadsImport walks the realistic migration: a repo
// coming from Beads (which already wrote its own AGENTS.md) runs
// `kata init --with-agents` and then `kata import --source-format beads`. The
// issues import and the AGENTS.md retains both the legacy content and kata's
// block through the whole flow.
func TestE2E_InitWithAgents_ThenBeadsImport(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")

	// A project migrating from Beads commonly already keeps an AGENTS.md.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "AGENTS.md"), //nolint:gosec // test fixture under TempDir
		[]byte("# Agent guidance\n\nLegacy notes from the Beads era.\n"), 0o644))

	realdaemon.InstallFakeBD(t)

	realdaemon.RunCLI(t, env, dir, "init", "--with-agents")

	out, err := realdaemon.RunCLICapture(t, env, dir, "import", "--source-format", "beads", "--as", "importer")
	require.NoError(t, err, "import output: %s", out)
	assert.Contains(t, out, "imported beads: created 1")

	// The imported issue is queryable through the normal read path.
	listOut := realdaemon.RunCLI(t, env, dir, "list", "--json")
	assert.Contains(t, listOut, "Live bead")

	// AGENTS.md survived the migration: legacy content + kata block coexist.
	content, err := os.ReadFile(filepath.Join(dir, "AGENTS.md")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(content), "Legacy notes from the Beads era.")
	assert.Contains(t, string(content), agentguide.BlockBegin)
	assert.Contains(t, string(content), agentguide.Contract)
}

func TestImportBeadsPromptsInitAndRetries(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubIsTTY(t, true)
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")
	realdaemon.InstallFakeBD(t)

	out, stderr, err := realdaemon.RunAtTerminal(t, env, dir, "y\n", "import", "--source-format", "beads", "--as", "importer")
	require.NoError(t, err)
	assert.Contains(t, stderr, "No Kata project here. Run kata init now? [y/N]")
	assert.Contains(t, out+stderr, "created and bound project")
	assert.Contains(t, out, "imported beads: created 1, updated 0, unchanged 0, comments 1, links 0")
	assert.FileExists(t, filepath.Join(dir, ".kata.toml"))
}

func TestImportBeadsInitializesWithSelectedProfileCredential(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubIsTTY(t, true)
	env := testenv.New(t, testenv.WithAuthToken("work-token"))
	personalHome, dir := t.TempDir(), t.TempDir()
	t.Setenv("KATA_HOME", personalHome)
	t.Setenv("KATA_DB", filepath.Join(personalHome, "kata.db"))
	t.Setenv("KATA_DSN", "")
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_AUTH_TOKEN", "personal-token")
	realdaemon.InstallFakeBD(t)

	uid := env.DB.InstanceUID()
	require.NoError(t, os.WriteFile(filepath.Join(env.Home, "config.toml"),
		[]byte("[auth]\ntoken = \"work-token\"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(personalHome, "config.toml"),
		[]byte(fmt.Sprintf("[[daemon]]\nname = \"work\"\nlocal = true\nhome = %q\ninstance_uid = %q\n", env.Home, uid)), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.toml"),
		[]byte("version = 1\n[project]\nname = \"spoke-project\"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.local.toml"),
		[]byte("version = 1\n[server]\ndaemon = \"work\"\n"), 0o600))
	profile, err := config.ResolveLocalProfile(config.CatalogDaemonConfig{
		Name: "work", Local: true, Home: env.Home, InstanceUID: uid,
	})
	require.NoError(t, err)
	ns, err := daemonruntime.NewNamespaceForHome(env.Home, profile.StorageID)
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		PID: os.Getpid(), Address: strings.TrimPrefix(env.URL, "http://"), Network: "tcp",
	})
	require.NoError(t, err)
	_, err = env.DB.ProjectByName(t.Context(), "spoke-project")
	require.ErrorIs(t, err, db.ErrNotFound)

	out, _, err := realdaemon.RunAtTerminal(t, nil, dir, "y\n", "import", "--source-format", "beads", "--as", "importer")

	require.NoError(t, err)
	assert.Contains(t, out, "imported beads: created 1, updated 0, unchanged 0, comments 1, links 0")
	_, err = env.DB.ProjectByName(t.Context(), "spoke-project")
	require.NoError(t, err)
}

func TestImportBeadsReimportDependencies(t *testing.T) {
	const foundation = `{"id":"b1","title":"Foundation","status":"open","created_at":"2026-05-01T10:00:00Z","updated_at":"2026-05-01T10:00:00Z","comment_count":0}`
	const walls = `{"id":"b2","title":"Walls","status":"open","created_at":"2026-05-01T10:00:00Z","updated_at":"2026-05-01T10:30:00Z","comment_count":0}`
	both := foundation + "\n" + walls
	dependent := func(kind string) string {
		return strings.TrimSuffix(both, "}") + `,"dependencies":[{"depends_on_id":"b1","type":"` + kind + `"}]}`
	}
	assertMissing := func(t *testing.T, env *testenv.Env, dir, formatFlag string, refs map[string]string) {
		t.Helper()
		out, warn, err := realdaemon.RunCLIWithErr(t, env, dir, "import", formatFlag, "beads", "--as", "alice")
		require.NoError(t, err)
		assert.Contains(t, out, "links 0")
		assert.Contains(t, warn, "warning: Beads issue b2 ("+refs["b2"]+") depends on b1 ("+refs["b1"]+")")
		assert.NotContains(t, warn, "--format beads")
		assert.Regexp(t, `kata edit --blocked-by `+refs["b1"]+` --workspace .* --as alice -- `+refs["b2"]+`\s*$`, warn)
	}
	importRefs := func(t *testing.T, env *testenv.Env, dir, export string) map[string]string {
		t.Helper()
		t.Setenv("KATA_TEST_BD_EXPORT", export)
		out := realdaemon.RunCLI(t, env, dir, "import", "--source-format", "beads", "--json")
		var result generated.ImportBatchResult
		require.NoError(t, json.Unmarshal([]byte(out), &result))
		refs := make(map[string]string)
		for _, item := range result.Items {
			refs[item.ExternalID] = item.IssueShortID
		}
		require.NotEmpty(t, refs["b1"])
		require.NotEmpty(t, refs["b2"])
		return refs
	}
	t.Run("reopened blocker", func(t *testing.T) {
		env, dir, _ := realdaemon.SetupCLIWorkspace(t)
		realdaemon.InstallFakeBD(t)
		closed := func(export string) string {
			return strings.Replace(export, `"status":"open"`, `"status":"closed","closed_at":"2026-05-01T10:00:00Z","close_reason":"done"`, 1)
		}
		refs := importRefs(t, env, dir, closed(both))
		realdaemon.RunCLI(t, env, dir, "reopen", refs["b1"])
		t.Setenv("KATA_TEST_BD_EXPORT", closed(dependent("blocks")))
		assertMissing(t, env, dir, "--source-format", refs)
	})
	t.Run("dependency only", func(t *testing.T) {
		env, dir, _ := realdaemon.SetupCLIWorkspace(t)
		realdaemon.InstallFakeBD(t)
		refs := importRefs(t, env, dir, both)
		t.Setenv("KATA_TEST_BD_EXPORT", dependent(" waits-for "))
		assertMissing(t, env, dir, "--format", refs)
	})
	for _, tc := range []struct{ name, initial string }{
		{"identical", dependent("blocks")},
		{"failed list", both},
		{"quiet", foundation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, dir, _ := realdaemon.SetupCLIWorkspace(t)
			realdaemon.InstallFakeBD(t)
			var lists atomic.Int32
			target, err := url.Parse(env.URL)
			require.NoError(t, err)
			proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issues") {
					assert.Equal(t, "open", r.URL.Query().Get("status"))
					assert.False(t, r.URL.Query().Has("compact"))
					if lists.Add(1) == 1 && tc.name == "failed list" {
						http.Error(w, "refused", http.StatusForbidden)
						return
					}
				}
				proxy.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)
			env.URL = srv.URL
			t.Setenv("KATA_TEST_BD_EXPORT", tc.initial)
			realdaemon.RunCLI(t, env, dir, "import", "--source-format", "beads")
			if tc.name == "identical" {
				assert.Equal(t, int32(1), lists.Swap(0))
			} else {
				assert.Zero(t, lists.Load())
			}
			t.Setenv("KATA_TEST_BD_EXPORT", dependent("blocks"))
			if tc.name == "quiet" {
				_, warn, err := realdaemon.RunCLIWithErr(t, env, dir, "import", "--source-format", "beads", "--quiet")
				require.NoError(t, err)
				assert.Empty(t, warn)
				assert.Zero(t, lists.Load())
				return
			}
			out, warn, err := realdaemon.RunCLIWithErr(t, env, dir, "import", "--source-format", "beads", "--agent")
			require.NoError(t, err)
			assert.Contains(t, out, "links=0")
			assert.Equal(t, int32(1), lists.Load())
			if tc.name == "failed list" {
				assert.Contains(t, warn, "could not check for missing Beads dependencies")
			} else {
				assert.Empty(t, warn)
			}
		})
	}
}
