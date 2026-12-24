package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/shlex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/testenv"
)

const projectInitHint = `run "kata init --project <name>" in the workspace root, or pass --project <name>`

func TestErrorHintsArchivedProjectRestoreAndInit(t *testing.T) {
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/example/spoke-project.git")
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	_, err = clitest.RunCmdOutput(t, env, "projects", "remove", "spoke-project")
	require.NoError(t, err)

	_, err = clitest.RunCmdOutput(t, env, "projects", "restore", clitest.Itoa(project.ID))
	require.NoError(t, err)
	_, err = clitest.RunCmdOutput(t, env, "--workspace", dir, "init")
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
			dir, _ := clitest.InitLocalBoundWorkspace(t, env, "bound-project")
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
			_, err = clitest.RunCmdOutput(t, env, args[1:]...)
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
				assert.Contains(t, stderr, "\nhint: "+projectInitHint+"\n")
			case "agent":
				assert.Contains(t, stderr, "\nHint: "+projectInitHint+"\n")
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
				assert.Equal(t, projectInitHint, got.Error.Hint)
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
	dir, _ := clitest.InitLocalBoundWorkspace(t, env, "example-project")
	ctx := clitest.ContextWithBaseURL(t.Context(), env.URL)
	newIssue := func(t *testing.T) string {
		return clitest.RunCLI(t, env, dir, "--quiet", "create", "hint fixture "+t.Name())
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
			clitest.RunCLI(t, env, dir, append([]string{"close", ref}, closeArgs...)...)
			return append([]string{"close", ref, "--idempotency-key", "close-retry"}, closeArgs...)
		}, "omit --idempotency-key to accept the current state"},
		{"claim if unowned", func(t *testing.T) []string {
			ref := newIssue(t)
			clitest.RunCLI(t, env, dir, "--as", "alice", "claim", ref)
			return []string{"--as", "bob", "claim", ref, "--if-unowned"}
		}, "choose another issue, or omit --if-unowned only for a deliberate retry"},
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
