package projectcmd

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// The alias of the other project ends in the name asked for, so only the exact
// project name tells the two apart.
func TestProjectsAttachMovesAliasToTheExactlyNamedProject(t *testing.T) {
	env := testenv.New(t)
	named, err := env.DB.CreateProject(t.Context(), "api")
	require.NoError(t, err)
	holder, err := env.DB.CreateProject(t.Context(), "org-api")
	require.NoError(t, err)
	_, err = env.DB.AttachAlias(t.Context(), holder.ID, "example.com/org/api", "git")
	require.NoError(t, err)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://example.com/org/api.git")
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(sub, 0o750))

	out := realdaemon.RunCLI(t, env, sub, "--agent", "projects", "attach", "api", "--reassign")

	assert.Equal(t, "OK project action=attach project=api alias=example.com/org/api changed=true", out)
	alias, err := env.DB.AliasByIdentity(t.Context(), "example.com/org/api")
	require.NoError(t, err)
	assert.Equal(t, named.ID, alias.ProjectID)
}

// Other project commands match an alias by its last part. Attach must not: it
// would bind the workspace to a project nobody named.
func TestProjectsAttachRefusesNameThatOnlyMatchesAnAlias(t *testing.T) {
	env := testenv.New(t)
	holder, err := env.DB.CreateProject(t.Context(), "org-api")
	require.NoError(t, err)
	_, err = env.DB.AttachAlias(t.Context(), holder.ID, "example.com/org/api", "git")
	require.NoError(t, err)

	_, err = realdaemon.RunCLICapture(t, env, t.TempDir(), "projects", "attach", "api")

	assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitNotFound).Message, `"api"`)
}

func TestProjectsAttachReportsNameThatIsAnotherProjectsID(t *testing.T) {
	env := testenv.New(t)
	first, err := env.DB.CreateProject(t.Context(), "alpha")
	require.NoError(t, err)
	name := strconv.FormatInt(first.ID, 10)
	_, err = env.DB.CreateProject(t.Context(), name)
	require.NoError(t, err)

	_, err = realdaemon.RunCLICapture(t, env, t.TempDir(), "projects", "attach", name)

	assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitValidation).Message, "ambiguous")
}

// A fresh clone: the file is there, and no command has attached the alias yet.
func TestProjectsAttachRefusesOtherBindingBeforeAnyAlias(t *testing.T) {
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "alpha")
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(dir, "beta"))

	_, err = realdaemon.RunCLICapture(t, env, dir, "projects", "attach", "alpha")

	refusal := clitest.RequireCLIError(t, err, cli.ExitConflict)
	assert.Equal(t, "project_binding_conflict", refusal.Code)
	_, err = env.DB.AliasByIdentity(t.Context(), "local://"+dir)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

// The file still has the old name of the project that holds the alias.
func TestProjectsAttachRepeatsAfterAProjectRename(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://example.com/org/example-workspace.git")
	require.NoError(t, config.WriteProjectConfig(dir, "old-name"))
	project, err := env.DB.CreateProject(t.Context(), "old-name")
	require.NoError(t, err)
	_, err = env.DB.AttachAlias(t.Context(), project.ID, "example.com/org/example-workspace", "git")
	require.NoError(t, err)
	_, err = env.DB.RenameProject(t.Context(), project.ID, "new-name")
	require.NoError(t, err)

	out := realdaemon.RunCLI(t, env, dir, "--agent", "projects", "attach", "new-name")

	assert.Equal(t, "OK project action=attach project=new-name alias=example.com/org/example-workspace changed=false", out)
}

// An older daemon answers the missing route without an API error code. A 404
// with one, such as an alias on a project the caller may not see, is no reason
// to upgrade.
func TestProjectsAttachTellsToUpgradeOnlyWithoutTheRoute(t *testing.T) {
	for body, code := range map[string]string{
		"404 page not found": "daemon_api_too_old",
		`{"status":404,"error":{"code":"not_found","message":"resource not found"}}`: "not_found",
	} {
		t.Run(code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(body))
					return
				}
				_, _ = w.Write([]byte(`{"projects":[{"id":1,"name":"alpha","aliases":[]}]}`))
			}))
			t.Cleanup(server.Close)

			_, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL),
				"--workspace", t.TempDir(), "projects", "attach", "alpha")

			var refusal *cli.Error
			require.ErrorAs(t, err, &refusal)
			assert.Equal(t, code, refusal.Code)
			assert.Equal(t, code == "daemon_api_too_old", strings.Contains(refusal.Hint, "upgrade the daemon"), refusal.Hint)
		})
	}
}
