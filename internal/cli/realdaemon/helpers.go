package realdaemon

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
	"go.kenn.io/kata/internal/version"
	"go.kenn.io/kata/pkg/client/generated"
)

// InitLocalBoundWorkspace creates a workspace binding without shelling out to
// git or exercising the daemon init endpoint. Most CLI tests only need a
// resolved project; init/git-specific tests should keep using InitBoundWorkspace.
func InitLocalBoundWorkspace(t testing.TB, env *testenv.Env, projectName string) (string, int64) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(dir, projectName))
	project, err := env.DB.CreateProject(ctx, projectName)
	require.NoError(t, err)
	_, err = env.DB.AttachAlias(ctx, project.ID, "local://"+dir, "local")
	require.NoError(t, err)
	return dir, project.ID
}

// CreateIssueViaHTTP creates an issue in dir's project via the testenv daemon.
// Returns the short_id from the response. Reused across destructive-ladder
// tests so each test doesn't have to resolve the project ID itself.
func CreateIssueViaHTTP(t *testing.T, env *testenv.Env, dir, title string) string {
	t.Helper()
	return CreateIssueViaHTTPFull(t, env, dir, title).ShortID
}

// CreateIssueViaHTTPFull is the same as CreateIssueViaHTTP but returns every
// identifier the test might need (row id, UID, short_id).
func CreateIssueViaHTTPFull(t *testing.T, env *testenv.Env, dir, title string) clitest.CreatedIssue {
	t.Helper()
	return postIssue(t, env, clitest.ResolvePIDViaHTTP(t, env.URL, dir), title)
}

func postIssue(t *testing.T, env *testenv.Env, projectID int64, title string) clitest.CreatedIssue {
	t.Helper()
	resp, err := clitest.APIClient(t, env.URL).CreateIssueWithResponse(t.Context(), &generated.CreateIssueRequestOptions{
		PathParams: &generated.CreateIssuePath{ProjectID: clitest.Itoa(projectID)},
		Body:       &generated.CreateIssueBody{Actor: new("tester"), Title: title},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	issue := resp.JSON200.Issue
	require.NotNil(t, issue.ProjectUID)
	return clitest.CreatedIssue{ID: issue.ID, UID: issue.UID, ProjectUID: *issue.ProjectUID, ShortID: issue.ShortID}
}

// RunCmdOutput executes a fresh root command with args and returns captured
// stdout plus any Execute error. ResetFlags is applied. If env is non-nil the
// daemon base URL is injected into the context. Use for non-workspace tests
// that need the daemon URL but not the --workspace flag.
func RunCmdOutput(t testing.TB, env *testenv.Env, args ...string) (string, error) {
	t.Helper()
	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs(args)
	ctx := t.Context()
	if env != nil {
		ctx = clitest.ContextWithBaseURL(ctx, env.URL)
	}
	cmd.SetContext(ctx)
	err := cmd.Execute()
	return buf.String(), err
}

// RunCmdCapture is RunCmdOutput with stdout and stderr kept separate.
func RunCmdCapture(t *testing.T, env *testenv.Env, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
	var so, se bytes.Buffer
	cmd.SetOut(&so)
	cmd.SetErr(&se)
	cmd.SetArgs(args)
	ctx := t.Context()
	if env != nil {
		ctx = clitest.ContextWithBaseURL(ctx, env.URL)
	}
	cmd.SetContext(ctx)
	err = cmd.Execute()
	return so.String(), se.String(), err
}

// RequireCmdOutput is RunCmdOutput with require.NoError on the result.
func RequireCmdOutput(t testing.TB, env *testenv.Env, args ...string) string {
	t.Helper()
	out, err := RunCmdOutput(t, env, args...)
	require.NoError(t, err)
	return out
}

// SetupMergeProjects creates the canonical "alpha" and "beta" projects, each
// with a matching git alias, used by ProjectsMerge tests.
func SetupMergeProjects(t *testing.T, env *testenv.Env) (alpha, beta db.Project) {
	t.Helper()
	ctx := t.Context()
	var err error
	alpha, err = env.DB.CreateProject(ctx, "alpha")
	require.NoError(t, err)
	beta, err = env.DB.CreateProject(ctx, "beta")
	require.NoError(t, err)
	_, err = env.DB.AttachAlias(ctx, alpha.ID, "github.com/wesm/alpha", "git")
	require.NoError(t, err)
	_, err = env.DB.AttachAlias(ctx, beta.ID, "github.com/wesm/beta", "git")
	require.NoError(t, err)
	return alpha, beta
}

// RunCLI executes a root command and returns the output.
func RunCLI(t testing.TB, env *testenv.Env, dir string, args ...string) string {
	t.Helper()
	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	fullArgs := append([]string{"--workspace", dir}, args...)
	cmd.SetArgs(fullArgs)
	cmd.SetContext(clitest.ContextWithBaseURL(t.Context(), env.URL))
	require.NoError(t, cmd.Execute())
	return strings.TrimSpace(buf.String())
}

// RunCLIAs is RunCLI with an explicit actor. It threads `--as <actor>`
// through so each invocation records the named actor rather than the
// test process's resolved default. Use when a test needs distinct
// actors on otherwise identical commands (e.g. audit filter-by-actor).
func RunCLIAs(t *testing.T, env *testenv.Env, dir, actor string, args ...string) string {
	t.Helper()
	return RunCLI(t, env, dir, append([]string{"--as", actor}, args...)...)
}

// RunCLICapture is the error-tolerant sibling of RunCLI: it runs a fresh root
// command bound to dir under env's daemon URL and returns combined
// stdout+stderr plus the Execute error. Use when a test needs to assert on a
// specific failure (Error code, exit status) instead of just succeeding.
func RunCLICapture(t *testing.T, env *testenv.Env, dir string, args ...string) (string, error) {
	t.Helper()
	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs(append([]string{"--workspace", dir}, args...))
	cmd.SetContext(clitest.ContextWithBaseURL(t.Context(), env.URL))
	err := cmd.Execute()
	return buf.String(), err
}

// RunCLIWithErr is RunCLICapture with stdout and stderr captured separately.
// On Execute failure the error message is also written to the stderr buffer
// (mirroring main.go's emitError for the human path) so tests can assert on
// stderr as the user would see it.
func RunCLIWithErr(t *testing.T, env *testenv.Env, dir string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
	var so, se bytes.Buffer
	cmd.SetOut(&so)
	cmd.SetErr(&se)
	cmd.SetArgs(append([]string{"--workspace", dir}, args...))
	cmd.SetContext(clitest.ContextWithBaseURL(t.Context(), env.URL))
	err = cmd.Execute()
	if err != nil {
		cli.EmitErrorForMode(&se, err, cli.OutputHuman, true)
	}
	return so.String(), se.String(), err
}

// SetupWorkspaceWithIssue initializes a test environment and workspace with
// a single issue. Returns the environment, workspace dir, project ID, and the
// created issue's short_id (suitable for use as a positional ref).
func SetupWorkspaceWithIssue(t *testing.T, issueTitle string) (*testenv.Env, string, int64, string) {
	env, dir, pid := SetupCLIWorkspace(t)
	short := CreateIssue(t, env, pid, issueTitle)
	return env, dir, pid, short
}

// SetupWorkspaceWithIssueOptions is SetupWorkspaceWithIssue with server
// options.
func SetupWorkspaceWithIssueOptions(
	t *testing.T, issueTitle string, opts ...testenv.Option,
) (*testenv.Env, string, int64, string) {
	env, dir, pid := SetupCLIWorkspaceOptions(t, opts...)
	short := CreateIssue(t, env, pid, issueTitle)
	return env, dir, pid, short
}

// SetupCLIWorkspace bundles ResetFlags, testenv.New, InitBoundWorkspace, and
// project ID resolution into one call. Use for CLI tests that seed their own
// issues; SetupWorkspaceWithIssue is the one-issue convenience wrapper.
func SetupCLIWorkspace(t testing.TB) (*testenv.Env, string, int64) {
	return SetupCLIWorkspaceOptions(t)
}

// SetupCLIWorkspaceOptions is SetupCLIWorkspace with server options.
func SetupCLIWorkspaceOptions(t testing.TB, opts ...testenv.Option) (*testenv.Env, string, int64) {
	t.Helper()
	clitest.ResetFlags(t)
	env := testenv.New(t, opts...)
	dir, pid := InitLocalBoundWorkspace(t, env, "kata")
	return env, dir, pid
}

// CreateIssue creates an issue via HTTP and returns its short_id. Tests can
// use the short_id directly as the positional ref on subsequent CLI calls.
func CreateIssue(t *testing.T, env *testenv.Env, projectID int64, title string) string {
	t.Helper()
	return postIssue(t, env, projectID, title).ShortID
}

// CreateLinkViaHTTP creates a link between two issues via HTTP. Used by tests
// that need a pre-existing link to exercise unlink/show/etc. Refs are
// short_ids or ULIDs (anything the daemon's {ref} path accepts).
func CreateLinkViaHTTP(t *testing.T, env *testenv.Env, projectID int64, fromRef, linkType, toRef string) {
	t.Helper()
	resp, err := clitest.APIClient(t, env.URL).CreateLinkWithResponse(t.Context(), &generated.CreateLinkRequestOptions{
		PathParams: &generated.CreateLinkPath{ProjectID: projectID, Ref: fromRef},
		Body:       &generated.CreateLinkBody{Actor: new("tester"), Type: generated.CreateLinkRequestBodyType(linkType), ToRef: toRef},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
}

// SetupCLIEnv combines the standard workspace initialization and server startup.
func SetupCLIEnv(t *testing.T) (*testenv.Env, string) {
	t.Helper()
	clitest.ResetFlags(t)
	env := testenv.New(t)
	dir, _ := InitLocalBoundWorkspace(t, env, "kata")
	return env, dir
}

// Fixture bundles a workspace-bound test environment with a fresh root
// command whose stdout/stderr write into a single shared buffer and whose
// context already carries the test daemon's base URL. Use NewFixture for
// CLI tests that need to inspect output or expect specific errors; RunCLI is
// preferable for plain success-path checks.
type Fixture struct {
	Env *testenv.Env
	Dir string
	cmd *cobra.Command
	Buf *bytes.Buffer
}

// NewFixture sets up ResetFlags, a fresh testenv, a bound workspace, and a
// new root command wired to a shared buffer and the daemon base URL context.
func NewFixture(t *testing.T) *Fixture {
	t.Helper()
	env, dir := SetupCLIEnv(t)
	cmd := clitest.NewRootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(clitest.ContextWithBaseURL(t.Context(), env.URL))
	return &Fixture{Env: env, Dir: dir, cmd: cmd, Buf: &buf}
}

// Execute runs the fixture's command with --workspace prepended to args.
func (f *Fixture) Execute(args ...string) error {
	f.cmd.SetArgs(append([]string{"--workspace", f.Dir}, args...))
	return f.cmd.Execute()
}

// FetchIssueViaHTTPWithComments is FetchIssueViaHTTP — it already returns the
// Comments field on IssueResponse — kept as a named alias so tests reading
// comments document their intent and survive future shape changes.
func FetchIssueViaHTTPWithComments(t *testing.T, env *testenv.Env, pid int64, ref string) clitest.IssueResponse {
	t.Helper()
	return FetchIssueViaHTTP(t, env, pid, ref)
}

// FetchIssueViaHTTP reads an issue.
func FetchIssueViaHTTP(t *testing.T, env *testenv.Env, pid int64, ref string) clitest.IssueResponse {
	t.Helper()
	resp, err := clitest.APIClient(t, env.URL).ShowIssueWithResponse(t.Context(), &generated.ShowIssueRequestOptions{
		PathParams: &generated.ShowIssuePath{ProjectID: pid, Ref: ref},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	var out clitest.IssueResponse
	require.NoError(t, json.Unmarshal(resp.Body, &out))
	return out
}

// RunAttnHook runs the real hidden command against env's live daemon. The
// launcher project directory, rather than hook stdin or process cwd, anchors
// normal workspace/project resolution.
func RunAttnHook(t *testing.T, env *testenv.Env, dir string, args ...string) error {
	t.Helper()
	clitest.ResetFlags(t)
	t.Setenv("CLAUDE_PROJECT_DIR", dir)
	cmd := clitest.NewRootCmd()
	var buf strings.Builder
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs(args)
	cmd.SetContext(clitest.ContextWithBaseURL(t.Context(), env.URL))
	return cmd.Execute()
}

// RunAtTerminal runs kata in dir as a person at a terminal typing input.
func RunAtTerminal(t *testing.T, env *testenv.Env, dir, input string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	clitest.StubIsTTY(t, true)
	return RunTyped(t, env, dir, input, args...)
}

// RunTyped runs kata in dir with input on a file stdin; callers set IsTTY.
func RunTyped(t *testing.T, env *testenv.Env, dir, input string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	stdinPath := filepath.Join(t.TempDir(), "stdin")
	require.NoError(t, os.WriteFile(stdinPath, []byte(input), 0o600))
	stdin, err := os.Open(stdinPath) //nolint:gosec // test-controlled path
	require.NoError(t, err)
	defer func() { _ = stdin.Close() }()
	return RunWithStdin(t, env, dir, stdin, args...)
}

// RunWithStdin runs a command with a file as standard input and output, so the
// command can check for a terminal.
func RunWithStdin(t *testing.T, env *testenv.Env, dir string, stdin *os.File, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	clitest.ResetFlags(t)
	stdoutPath := filepath.Join(t.TempDir(), "stdout")
	out, err := os.Create(stdoutPath) //nolint:gosec // test-controlled path
	require.NoError(t, err)
	defer func() { _ = out.Close() }()
	stderrPath := filepath.Join(t.TempDir(), "stderr")
	errFile, err := os.Create(stderrPath) //nolint:gosec // test-controlled path
	require.NoError(t, err)
	defer func() { _ = errFile.Close() }()
	cmd := clitest.NewRootCmd()
	cmd.SetIn(stdin)
	cmd.SetOut(out)
	cmd.SetErr(errFile)
	cmd.SetArgs(append([]string{"--workspace", dir}, args...))
	ctx := t.Context()
	if env != nil {
		ctx = clitest.ContextWithBaseURL(ctx, env.URL)
	}
	cmd.SetContext(ctx)
	runErr := cmd.Execute()
	bs, readErr := os.ReadFile(stdoutPath) //nolint:gosec // test-controlled path
	require.NoError(t, readErr)
	es, readErr := os.ReadFile(stderrPath) //nolint:gosec // test-controlled path
	require.NoError(t, readErr)
	return string(bs), string(es), runErr
}

// OpenKataTestDB opens a SQLite store at path.
func OpenKataTestDB(t *testing.T, path string) *sqlitestore.Store {
	t.Helper()
	ctx := t.Context()
	d, err := testfix.OpenSQLite(ctx, path)
	require.NoError(t, err)
	return d
}

// PipeServer starts a TCP listener on a random loopback port, registers
// GET /api/v1/ping, and returns the host:port address and a cleanup function.
func PipeServer(t *testing.T) (addr string, cleanup func()) {
	t.Helper()
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pipeServer: listen: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/ping", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, map[string]any{
			"ok":      true,
			"service": "kata",
			"version": version.Version,
			"pid":     os.Getpid(),
		})
	})
	go func() { _ = http.Serve(l, mux) }() //nolint:gosec // test-only, loopback only
	return l.Addr().String(), func() { _ = l.Close() }
}

// ClosedLoopbackAddr returns a loopback address that nothing listens on.
func ClosedLoopbackAddr(t *testing.T) string {
	t.Helper()
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	return addr
}

// StoppedProfileCLI creates a workspace bound to a named local daemon that is
// not running.
func StoppedProfileCLI(t *testing.T) (home, workspace, instanceUID, projectUID string) {
	t.Helper()
	personal := t.TempDir()
	home, workspace = t.TempDir(), t.TempDir()
	t.Setenv("KATA_HOME", personal)
	t.Setenv("KATA_DB", "")
	t.Setenv("KATA_DSN", "")
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_AUTH_TOKEN", "personal-token")
	t.Chdir(workspace)
	store, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	instanceUID = store.InstanceUID()
	project, err := store.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	projectUID = project.UID
	require.NoError(t, store.Close())
	require.NoError(t, os.WriteFile(filepath.Join(personal, "config.toml"), []byte(fmt.Sprintf(`[[daemon]]
name = "work"
local = true
home = %q
instance_uid = %q
`, home, instanceUID)), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = 1\n[project]\nname = \"spoke-project\"\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.local.toml"), []byte("version = 1\n[server]\ndaemon = \"work\"\n"), 0600))
	return
}
