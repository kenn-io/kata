package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/shlex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func TestErrorHintsArchivedProjectRestoreAndInit(t *testing.T) {
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/example/spoke-project.git")
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	_, err = realdaemon.RunCmdOutput(t, env, "projects", "remove", "spoke-project")
	require.NoError(t, err)

	_, err = realdaemon.RunCmdOutput(t, env, "projects", "restore", clitest.Itoa(project.ID))
	require.NoError(t, err)
	_, err = realdaemon.RunCmdOutput(t, env, "--workspace", dir, "init")
	require.NoError(t, err)
	alias, err := env.DB.AliasByIdentity(t.Context(), "github.com/example/spoke-project")
	require.NoError(t, err)
	assert.Equal(t, project.ID, alias.ProjectID)
}

func TestErrorHintsCreateCommand(t *testing.T) {
	for _, name := range []string{"team's $project", "-flag"} {
		t.Run(name, func(t *testing.T) {
			clitest.SetupKataEnv(t)
			t.Setenv("KATA_SERVER", "")
			env := testenv.New(t)
			dir, _ := realdaemon.InitLocalBoundWorkspace(t, env, "bound-project")
			_, stderr, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), env.URL), "--workspace", dir, "--project", name, "list")
			require.Error(t, err)
			_, hint, ok := strings.Cut(stderr, "\nhint: run ")
			require.True(t, ok, stderr)
			command, _, ok := strings.Cut(hint, "\n")
			require.True(t, ok, stderr)
			args, err := shlex.Split(command)
			require.NoError(t, err)
			require.NotEmpty(t, args)
			require.Equal(t, "kata", args[0])
			_, err = realdaemon.RunCmdOutput(t, env, args[1:]...)
			require.NoError(t, err)
			_, err = env.DB.ProjectByName(t.Context(), name)
			require.NoError(t, err)
		})
	}
}

func TestErrorHintsUnboundWorkspace(t *testing.T) {
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	env := testenv.New(t)
	workspace := t.TempDir()
	for _, mode := range []string{"human", "agent", "json"} {
		t.Run(mode, func(t *testing.T) {
			stdout, stderr, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), env.URL),
				"--workspace", workspace, "list", "--format", mode)
			require.Error(t, err)
			assert.Equal(t, cli.ExitNotFound, cli.ExitCodeForErr(err, cli.RunEEntered))
			assert.Empty(t, stdout)
			switch mode {
			case "human":
				assert.Contains(t, stderr, "\nhint: "+clitest.ProjectInitHint+"\n")
			case "agent":
				assert.Contains(t, stderr, "\nHint: "+clitest.ProjectInitHint+"\n")
				assert.True(t, strings.HasPrefix(stderr, "ERR list not_found:"))
			case "json":
				var got struct {
					Error struct {
						Hint     string `json:"hint"`
						Code     string `json:"code"`
						ExitCode int    `json:"exit_code"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal([]byte(stderr), &got))
				assert.Equal(t, clitest.ProjectInitHint, got.Error.Hint)
				assert.Equal(t, "project_not_initialized", got.Error.Code)
				assert.Equal(t, cli.ExitNotFound, got.Error.ExitCode)
			}
		})
	}
}

func TestErrorHintsOutputAndOmission(t *testing.T) {
	for _, tc := range []struct{ name, field, want string }{
		{"present", `,"hint":"try again"`, "try again"},
		{"absent", "", ""},
		{"empty", `,"hint":""`, ""},
		{"null", `,"hint":null`, ""},
	} {
		for _, mode := range []cli.OutputMode{cli.OutputHuman, cli.OutputAgent, cli.OutputJSON} {
			t.Run(fmt.Sprintf("%s/%s", tc.name, mode), func(t *testing.T) {
				body := `{"error":{"code":"idempotency_mismatch","message":"conflict"` + tc.field + `}}`
				var out bytes.Buffer
				cli.EmitErrorForMode(&out, cli.APIErrFromBody(http.StatusConflict, []byte(body)), mode, true)
				text := out.String()
				assert.Contains(t, text, "conflict")
				if tc.want == "" {
					assert.NotContains(t, strings.ToLower(text), "hint")
					return
				}
				switch mode {
				case cli.OutputHuman:
					assert.Contains(t, text, "\nhint: try again\n")
				case cli.OutputAgent:
					assert.Contains(t, text, "\nHint: try again\n")
				case cli.OutputJSON:
					assert.Contains(t, text, `"hint":"try again"`)
				}
			})
		}
	}
}

func TestErrorHintsAgentKeepsFollowupOnOneLine(t *testing.T) {
	cliErr := cli.APIErrFromBody(http.StatusNotFound, []byte(`{"error":{"code":"project_not_initialized","message":"missing\nextra message","hint":"try again\nextra hint"}}`))
	var out bytes.Buffer
	cli.EmitAgentError(&out, "list", cliErr)
	assert.Equal(t, "ERR list not_found: missing\nHint: try again\n", out.String())
}

func TestErrorHintsNameCLIFlags(t *testing.T) {
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	env := testenv.New(t)
	dir, _ := realdaemon.InitLocalBoundWorkspace(t, env, "example-project")
	ctx := clitest.ContextWithBaseURL(t.Context(), env.URL)
	newIssue := func(t *testing.T) string {
		return realdaemon.RunCLI(t, env, dir, "--quiet", "create", "hint fixture "+t.Name())
	}
	closeArgs := []string{"--done", "--commit", "abc1234", "--message", "Closed the hint fixture after verifying the scenario."}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) []string
		hint  string
	}{
		{"projects remove", func(t *testing.T) []string {
			newIssue(t)
			return []string{"projects", "remove", "example-project"}
		}, "close or purge the open issues first, or pass --force"},
		{"projects detach", func(*testing.T) []string {
			return []string{"projects", "detach", "local://" + dir}
		}, "pass --force to drop it anyway, or attach a replacement alias first"},
		{"close already closed", func(t *testing.T) []string {
			ref := newIssue(t)
			realdaemon.RunCLI(t, env, dir, append([]string{"close", ref}, closeArgs...)...)
			return append([]string{"close", ref, "--idempotency-key", "close-retry"}, closeArgs...)
		}, "omit --idempotency-key to accept the current state"},
		{"claim if unowned", func(t *testing.T) []string {
			ref := newIssue(t)
			realdaemon.RunCLI(t, env, dir, "--as", "alice", "claim", ref)
			return []string{"--as", "bob", "claim", ref, "--if-unowned"}
		}, "choose another issue or check kata status <ref>"},
		{"list empty meta key", func(*testing.T) []string {
			return []string{"list", "--meta", "=value"}
		}, "pass --meta key or --meta key=value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--workspace", dir, "--agent"}, tc.setup(t)...)
			_, stderr, err := clitest.ExecuteRootCapture(t, ctx, args...)
			require.Error(t, err)
			assert.Contains(t, stderr, "\nHint: "+tc.hint+"\n")
		})
	}
}

func extractBacktickCommand(t *testing.T, hint string) []string {
	t.Helper()
	_, rest, ok := strings.Cut(hint, "`")
	require.True(t, ok, "expected backtick-quoted command in hint %q", hint)
	command, _, ok := strings.Cut(rest, "`")
	require.True(t, ok, "expected closing backtick in hint %q", hint)
	args, err := shlex.Split(command)
	require.NoError(t, err, "split %q", command)
	require.NotEmpty(t, args)
	require.Equal(t, "kata", args[0])
	return args[1:]
}

func TestDaemonErrorHintsTargetSameDaemon(t *testing.T) {
	setupPair := func(t *testing.T) (localEnv, teamEnv *testenv.Env, localWorkID, teamOldLabID, localGardenID, teamAtticID int64) {
		t.Helper()
		localEnv = testenv.New(t)
		teamEnv = testenv.New(t, testenv.WithAuthToken("fixture-token"))
		t.Setenv("KATA_HOME", localEnv.Home)
		t.Setenv("KATA_DB", "")
		t.Setenv("KATA_DSN", "")
		t.Setenv("KATA_SERVER", "")
		t.Setenv("KATA_AUTH_TOKEN", "")
		require.NoError(t, clitest.WriteRuntimeFor(localEnv.Home, strings.TrimPrefix(localEnv.URL, "http://")))
		// Give both daemons projects with matching numeric IDs so an unscoped
		// id:N hint would hit the wrong project on the local daemon.
		localWork, err := localEnv.DB.CreateProject(t.Context(), "shared-work")
		require.NoError(t, err)
		localGarden, err := localEnv.DB.CreateProject(t.Context(), "garden")
		require.NoError(t, err)
		_, _, err = localEnv.DB.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: localGarden.ID, Actor: "tester"})
		require.NoError(t, err)

		teamOldLab, err := teamEnv.DB.CreateProject(t.Context(), "old-lab")
		require.NoError(t, err)
		teamAttic, err := teamEnv.DB.CreateProject(t.Context(), "attic")
		require.NoError(t, err)
		_, _, err = teamEnv.DB.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: teamAttic.ID, Actor: "tester"})
		require.NoError(t, err)

		require.Equal(t, localWork.ID, teamOldLab.ID)
		require.Equal(t, localGarden.ID, teamAttic.ID)
		return localEnv, teamEnv, localWork.ID, teamOldLab.ID, localGarden.ID, teamAttic.ID
	}

	writeTeamCatalog := func(t *testing.T, home, teamURL string, active bool) {
		t.Helper()
		catalog := fmt.Sprintf("[[daemon]]\nname = \"team\"\nurl = %q\ntoken = \"fixture-token\"\n", teamURL)
		if active {
			catalog = "active_daemon = \"team\"\n" + catalog
		}
		require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(catalog), 0o600))
	}

	t.Run("explicit --daemon flag", func(t *testing.T) {
		localEnv, teamEnv, localWorkID, teamOldLabID, localGardenID, teamAtticID := setupPair(t)
		t.Setenv("KATA_HOME", localEnv.Home)
		t.Setenv("KATA_SERVER", "")
		t.Setenv("KATA_AUTH_TOKEN", "")
		writeTeamCatalog(t, localEnv.Home, teamEnv.URL, false)
		t.Chdir(t.TempDir())

		for _, mode := range []string{"human", "agent", "json"} {
			_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(),
				"--daemon", "team", "projects", "purge", "old-lab", "--force", "--confirm", "PURGE old-lab", "--format", mode)
			require.Error(t, err)
			wantCmd := fmt.Sprintf("kata projects remove --daemon team id:%d", teamOldLabID)
			switch mode {
			case "human":
				assert.Contains(t, stderr, "\nhint: run `"+wantCmd+"` first\n")
			case "agent":
				assert.Contains(t, stderr, "\nHint: run `"+wantCmd+"` first\n")
			case "json":
				env := clitest.ParseErrorEnvelope(t, []byte(stderr))
				assert.Equal(t, "run `"+wantCmd+"` first", env.Error.Hint)
			}
		}

		// Follow the purge hint and verify it archives team's old-lab, not local's shared-work.
		_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(),
			"--daemon", "team", "projects", "purge", "old-lab", "--force", "--confirm", "PURGE old-lab", "--json")
		require.Error(t, err)
		removeArgs := extractBacktickCommand(t, clitest.ParseErrorEnvelope(t, []byte(stderr)).Error.Hint)
		_, stderr, err = clitest.ExecuteRootCapture(t, t.Context(), removeArgs...)
		require.NoError(t, err, stderr)

		gotTeamOldLab, err := teamEnv.DB.ProjectByID(t.Context(), teamOldLabID)
		require.NoError(t, err)
		assert.NotNil(t, gotTeamOldLab.DeletedAt, "suggested remove command must archive old-lab on team")
		gotLocalWork, err := localEnv.DB.ProjectByID(t.Context(), localWorkID)
		require.NoError(t, err)
		assert.Nil(t, gotLocalWork.DeletedAt, "suggested remove command must not archive shared-work on local")

		// Follow the create-archived hint and verify it restores team's attic, not local's garden.
		_, stderr, err = clitest.ExecuteRootCapture(t, t.Context(),
			"--daemon", "team", "projects", "create", "attic", "--json")
		require.Error(t, err)
		createHint := clitest.ParseErrorEnvelope(t, []byte(stderr)).Error.Hint
		assert.Equal(t, fmt.Sprintf("run `kata projects restore --daemon team id:%d` or pick a different name", teamAtticID), createHint)
		restoreArgs := extractBacktickCommand(t, createHint)
		_, stderr, err = clitest.ExecuteRootCapture(t, t.Context(), restoreArgs...)
		require.NoError(t, err, stderr)

		gotTeamAttic, err := teamEnv.DB.ProjectByID(t.Context(), teamAtticID)
		require.NoError(t, err)
		assert.Nil(t, gotTeamAttic.DeletedAt, "suggested restore command must restore attic on team")
		gotLocalGarden, err := localEnv.DB.ProjectByID(t.Context(), localGardenID)
		require.NoError(t, err)
		assert.NotNil(t, gotLocalGarden.DeletedAt, "suggested restore command must not restore garden on local")
	})

	t.Run("active_daemon in config", func(t *testing.T) {
		localEnv, teamEnv, _, teamOldLabID, _, _ := setupPair(t)
		t.Setenv("KATA_HOME", localEnv.Home)
		t.Setenv("KATA_SERVER", "")
		t.Setenv("KATA_AUTH_TOKEN", "")
		writeTeamCatalog(t, localEnv.Home, teamEnv.URL, true)
		t.Chdir(t.TempDir())

		_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(),
			"projects", "purge", "old-lab", "--force", "--confirm", "PURGE old-lab", "--json")
		require.Error(t, err)
		assert.Equal(t, fmt.Sprintf("run `kata projects remove --daemon team id:%d` first", teamOldLabID),
			clitest.ParseErrorEnvelope(t, []byte(stderr)).Error.Hint)
	})

	t.Run("url-only workspace config runs from another folder", func(t *testing.T) {
		localEnv, teamEnv, localWorkID, teamOldLabID, _, _ := setupPair(t)
		t.Setenv("KATA_HOME", localEnv.Home)
		t.Setenv("KATA_SERVER", "")
		t.Setenv("KATA_AUTH_TOKEN", "fixture-token")
		ws := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(ws, ".kata.local.toml"),
			[]byte(fmt.Sprintf("version = 1\n[server]\nurl = %q\n", teamEnv.URL)), 0o600))
		testfix.WriteKataToml(t, ws, "old-lab")
		t.Chdir(ws)

		_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(),
			"projects", "purge", "old-lab", "--force", "--confirm", "PURGE old-lab", "--json")
		require.Error(t, err)
		hint := clitest.ParseErrorEnvelope(t, []byte(stderr)).Error.Hint
		assert.Contains(t, hint, "--workspace ")
		assert.NotContains(t, hint, teamEnv.URL)

		// Running the suggested command from a different directory still reaches team.
		t.Chdir(t.TempDir())
		removeArgs := extractBacktickCommand(t, hint)
		_, stderr, err = clitest.ExecuteRootCapture(t, t.Context(), removeArgs...)
		require.NoError(t, err, stderr)

		gotTeamOldLab, err := teamEnv.DB.ProjectByID(t.Context(), teamOldLabID)
		require.NoError(t, err)
		assert.NotNil(t, gotTeamOldLab.DeletedAt)
		gotLocalWork, err := localEnv.DB.ProjectByID(t.Context(), localWorkID)
		require.NoError(t, err)
		assert.Nil(t, gotLocalWork.DeletedAt)
	})

	t.Run("default local daemon adds no extra flag", func(t *testing.T) {
		localEnv, _, localWorkID, _, _, _ := setupPair(t)
		t.Setenv("KATA_HOME", localEnv.Home)
		t.Setenv("KATA_SERVER", "")
		t.Setenv("KATA_AUTH_TOKEN", "")
		t.Chdir(t.TempDir())

		_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(),
			"projects", "purge", "shared-work", "--force", "--confirm", "PURGE shared-work", "--json")
		require.Error(t, err)
		assert.Equal(t, fmt.Sprintf("run `kata projects remove id:%d` first", localWorkID),
			clitest.ParseErrorEnvelope(t, []byte(stderr)).Error.Hint)
	})
}
