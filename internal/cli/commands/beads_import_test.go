package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/agentguide"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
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

func TestImportBeadsSkipsRenamedProject(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubIsTTY(t, true)
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "shop")
	require.NoError(t, err)
	_, _, _, err = env.DB.RenameProjectAndEvent(t.Context(), project.ID, "store", "tester")
	require.NoError(t, err)
	dir := t.TempDir()
	testfix.WriteKataToml(t, dir, "shop")
	realdaemon.InstallFakeBD(t)

	_, stderr, err := realdaemon.RunAtTerminal(t, env, dir, "y\n", "import", "--source-format", "beads", "--as", "importer")

	got := clitest.RequireCLIError(t, err, cli.ExitNotFound)
	assert.Equal(t, "project shop was renamed to store", got.Message)
	assert.NotContains(t, stderr, cli.InitOfferPrompt)
	_, err = env.DB.ProjectByName(t.Context(), "shop")
	require.ErrorIs(t, err, db.ErrNotFound)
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
