package clitest

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"
	gitcmd "go.kenn.io/kit/git/cmd"
	"go.kenn.io/kit/safefileio"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
	"go.kenn.io/kata/internal/version"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// SetupKataEnv points KATA_HOME and KATA_DB at a fresh temp dir so the test
// runs in isolation from any developer-local state. Returns the temp dir.
func SetupKataEnv(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("KATA_HOME", tmp)
	t.Setenv("KATA_DB", filepath.Join(tmp, "kata.db"))
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	return tmp
}

// OpenKataTestDB opens a SQLite store at path.
func OpenKataTestDB(t *testing.T, path string) *sqlitestore.Store {
	t.Helper()
	ctx := t.Context()
	d, err := testfix.OpenSQLite(ctx, path)
	require.NoError(t, err)
	return d
}

// ExecuteRoot runs the given cobra command with args and returns stdout. It
// fails the test if Execute returns an error. Use for non-workspace tests
// (daemon, etc.); workspace-bound tests should use RunCLI instead.
func ExecuteRoot(t *testing.T, cmd *cobra.Command, args ...string) []byte {
	t.Helper()
	ResetFlags(t)
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs(args)
	require.NoError(t, cmd.Execute())
	return buf.Bytes()
}

// ExecuteRootCapture runs a fresh root cobra command with the given context
// and args, returning captured stdout, stderr, and any Execute error. Unlike
// ExecuteRoot it does not fail on error — callers decide how to react (assert
// success, expect a specific error, or ignore for tail/timeout cases).
//
//nolint:revive // test helper: t *testing.T conventionally precedes ctx.
func ExecuteRootCapture(t *testing.T, ctx context.Context, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	ResetFlags(t)
	cmd := NewRootCmd()
	var so, se bytes.Buffer
	cmd.SetOut(&so)
	cmd.SetErr(&se)
	cmd.SetArgs(args)
	cmd.SetContext(ctx)
	err = cmd.Execute()
	if err != nil {
		cli.EmitRootError(&se, cmd, args, err, cli.RunEEntered)
	}
	return so.String(), se.String(), err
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

// WriteRuntimeFor writes a daemon.<pid>.json inside the namespace DataDir that
// resolves from the given KATA_HOME (tmp). The test must have already called
// t.Setenv("KATA_HOME", tmp) and t.Setenv("KATA_DB", ...) before this.
func WriteRuntimeFor(home, addr string) error {
	ns, err := daemonruntime.NewNamespace()
	if err != nil {
		return err
	}
	if err := ns.EnsureDirs(); err != nil {
		return err
	}
	rec := kitdaemon.RuntimeRecord{
		PID:       os.Getpid(),
		Address:   addr,
		Metadata:  map[string]string{"db_path": home + "/kata.db"},
		StartedAt: time.Now().UTC(),
	}
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(rec)
	return err
}

// ContextWithBaseURL injects a daemon base URL into the context so CLI
// commands bypass real daemon discovery during tests.
func ContextWithBaseURL(ctx context.Context, url string) context.Context {
	return context.WithValue(ctx, client.BaseURLKey{}, url)
}

// RunGit executes `git <args>` in dir and fails the test on error. Use for
// test setup that needs to initialize a workspace, configure remotes, etc.
func RunGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	stdout, stderr, err := gitcmd.New().Run(t.Context(), dir, nil, args...)
	require.NoErrorf(t, err, "git %v: %s%s", args, stdout, stderr)
}

// PostJSON marshals reqBody, POSTs to url, asserts a 200 response, and decodes
// the JSON body into Resp. Use for daemon API helpers that read the response.
func PostJSON[Resp any](t *testing.T, url string, reqBody any) Resp {
	t.Helper()
	body, err := json.Marshal(reqBody)
	require.NoError(t, err)
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, reqErr)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // test-only loopback
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equalf(t, 200, resp.StatusCode, "POST %s", url)
	var out Resp
	require.NoError(t, json.UnmarshalRead(resp.Body, &out))
	return out
}

// PostJSONOK is PostJSON without a response body: marshal, POST, assert 200,
// discard. Use for daemon API helpers that don't care about the response.
func PostJSONOK(t *testing.T, url string, reqBody any) {
	t.Helper()
	body, err := json.Marshal(reqBody)
	require.NoError(t, err)
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, reqErr)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // test-only loopback
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equalf(t, 200, resp.StatusCode, "POST %s", url)
}

// GetJSON GETs url, asserts a 200 response, and decodes the body into Resp.
func GetJSON[Resp any](t *testing.T, url string) Resp {
	t.Helper()
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	require.NoError(t, reqErr)
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // test-only loopback
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equalf(t, 200, resp.StatusCode, "GET %s", url)
	var out Resp
	require.NoError(t, json.UnmarshalRead(resp.Body, &out))
	return out
}

// InitBoundWorkspace creates a temporary git workspace, adds a git remote, and
// registers it with the test daemon via POST /api/v1/projects. Returns the
// workspace directory path.
func InitBoundWorkspace(t *testing.T, baseURL, origin string) string {
	t.Helper()
	dir, actor := t.TempDir(), "user-a"
	RunGit(t, dir, "init", "--quiet")
	RunGit(t, dir, "remote", "add", "origin", origin)
	resp, err := apiClient(t, baseURL).InitProjectWithResponse(t.Context(), &generated.InitProjectRequestOptions{
		Body: &generated.InitProjectBody{StartPath: &dir, Actor: &actor},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	return dir
}

// apiClient returns an API client for a test daemon that needs no token.
func apiClient(t *testing.T, baseURL string) *kataclient.Client {
	t.Helper()
	client, err := kataclient.NewWithHTTPClient(baseURL, http.DefaultClient)
	require.NoError(t, err)
	return client
}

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

// ResolvePIDViaHTTP calls POST /api/v1/projects/resolve with start_path and
// returns the resolved project ID.
func ResolvePIDViaHTTP(t *testing.T, baseURL, startPath string) int64 {
	t.Helper()
	resp, err := apiClient(t, baseURL).ResolveProjectWithResponse(t.Context(), &generated.ResolveProjectRequestOptions{
		Body: &generated.ResolveProjectBody{StartPath: &startPath},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	return resp.JSON200.Project.ID
}

// Itoa formats an ID.
func Itoa(n int64) string { return strconv.FormatInt(n, 10) }

// CreatedIssue captures the wire fields tests need after creating an issue:
// the short_id (for ref-bearing URLs and human assertions), the UID (for
// ULID-form refs), and the database row id (for low-level DB lookups in
// tests that bypass the API).
type CreatedIssue struct {
	ID         int64
	UID        string
	ProjectUID string
	ShortID    string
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
func CreateIssueViaHTTPFull(t *testing.T, env *testenv.Env, dir, title string) CreatedIssue {
	t.Helper()
	return postIssue(t, env, ResolvePIDViaHTTP(t, env.URL, dir), title)
}

func postIssue(t *testing.T, env *testenv.Env, projectID int64, title string) CreatedIssue {
	t.Helper()
	resp, err := apiClient(t, env.URL).CreateIssueWithResponse(t.Context(), &generated.CreateIssueRequestOptions{
		PathParams: &generated.CreateIssuePath{ProjectID: Itoa(projectID)},
		Body:       &generated.CreateIssueBody{Actor: new("tester"), Title: title},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	issue := resp.JSON200.Issue
	require.NotNil(t, issue.ProjectUID)
	return CreatedIssue{ID: issue.ID, UID: issue.UID, ProjectUID: *issue.ProjectUID, ShortID: issue.ShortID}
}

// ResetFlags restores global flag state for cobra tests. Use t.Cleanup so
// LIFO ordering plays nicely with other cleanups.
func ResetFlags(t testing.TB) {
	t.Helper()
	saved := cli.Flags
	cli.Flags = cli.GlobalFlags{}
	t.Cleanup(func() { cli.Flags = saved })
}

// StubIsTTY swaps the package-level IsTTY hook for a constant-valued stub
// during the test. Required for the noninteractive-stdin branch of
// ResolveConfirm: `go test` from a developer's terminal otherwise sees the
// real stdin as a TTY, which would make the assertion flaky.
func StubIsTTY(t *testing.T, want bool) {
	t.Helper()
	saved := cli.IsTTY
	cli.IsTTY = func(*os.File) bool { return want }
	t.Cleanup(func() { cli.IsTTY = saved })
}

// RunCmdOutput executes a fresh root command with args and returns captured
// stdout plus any Execute error. ResetFlags is applied. If env is non-nil the
// daemon base URL is injected into the context. Use for non-workspace tests
// that need the daemon URL but not the --workspace flag.
func RunCmdOutput(t testing.TB, env *testenv.Env, args ...string) (string, error) {
	t.Helper()
	ResetFlags(t)
	cmd := NewRootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs(args)
	ctx := t.Context()
	if env != nil {
		ctx = ContextWithBaseURL(ctx, env.URL)
	}
	cmd.SetContext(ctx)
	err := cmd.Execute()
	return buf.String(), err
}

// RunCmdCapture is RunCmdOutput with stdout and stderr kept separate.
func RunCmdCapture(t *testing.T, env *testenv.Env, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	ResetFlags(t)
	cmd := NewRootCmd()
	var so, se bytes.Buffer
	cmd.SetOut(&so)
	cmd.SetErr(&se)
	cmd.SetArgs(args)
	ctx := t.Context()
	if env != nil {
		ctx = ContextWithBaseURL(ctx, env.URL)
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
	ResetFlags(t)
	cmd := NewRootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	fullArgs := append([]string{"--workspace", dir}, args...)
	cmd.SetArgs(fullArgs)
	cmd.SetContext(ContextWithBaseURL(t.Context(), env.URL))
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
	ResetFlags(t)
	cmd := NewRootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs(append([]string{"--workspace", dir}, args...))
	cmd.SetContext(ContextWithBaseURL(t.Context(), env.URL))
	err := cmd.Execute()
	return buf.String(), err
}

// RunCLIWithErr is RunCLICapture with stdout and stderr captured separately.
// On Execute failure the error message is also written to the stderr buffer
// (mirroring main.go's emitError for the human path) so tests can assert on
// stderr as the user would see it.
func RunCLIWithErr(t *testing.T, env *testenv.Env, dir string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	ResetFlags(t)
	cmd := NewRootCmd()
	var so, se bytes.Buffer
	cmd.SetOut(&so)
	cmd.SetErr(&se)
	cmd.SetArgs(append([]string{"--workspace", dir}, args...))
	cmd.SetContext(ContextWithBaseURL(t.Context(), env.URL))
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
	ResetFlags(t)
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
	resp, err := apiClient(t, env.URL).CreateLinkWithResponse(t.Context(), &generated.CreateLinkRequestOptions{
		PathParams: &generated.CreateLinkPath{ProjectID: projectID, Ref: fromRef},
		Body:       &generated.CreateLinkBody{Actor: new("tester"), Type: generated.CreateLinkRequestBodyType(linkType), ToRef: toRef},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
}

// SetupCLIEnv combines the standard workspace initialization and server startup.
func SetupCLIEnv(t *testing.T) (*testenv.Env, string) {
	t.Helper()
	ResetFlags(t)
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
	cmd := NewRootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(ContextWithBaseURL(t.Context(), env.URL))
	return &Fixture{Env: env, Dir: dir, cmd: cmd, Buf: &buf}
}

// Execute runs the fixture's command with --workspace prepended to args.
func (f *Fixture) Execute(args ...string) error {
	f.cmd.SetArgs(append([]string{"--workspace", f.Dir}, args...))
	return f.cmd.Execute()
}

// RootSubcommands returns the freshly constructed root command's subcommands
// keyed by name. Use to assert subcommand registration without iterating
// cmd.Commands() in every advertise test.
func RootSubcommands() map[string]*cobra.Command {
	cmd := NewRootCmd()
	out := make(map[string]*cobra.Command, len(cmd.Commands()))
	for _, sub := range cmd.Commands() {
		out[sub.Name()] = sub
	}
	return out
}

// ErrorEnvelope mirrors the JSON envelope emitted by emitError under
// --json. Tests assert on Kind/Code/Message/ExitCode; fields the test does not
// care about decode to their zero value.
type ErrorEnvelope struct {
	Error struct {
		Kind     string         `json:"kind"`
		Code     string         `json:"code"`
		Message  string         `json:"message"`
		Hint     string         `json:"hint"`
		ExitCode int            `json:"exit_code"`
		Data     jsontext.Value `json:"data"`
	} `json:"error"`
}

// ParseErrorEnvelope unmarshals a --json error payload, failing the test with
// the raw bytes if the payload isn't parseable JSON.
func ParseErrorEnvelope(t *testing.T, data []byte) ErrorEnvelope {
	t.Helper()
	var got ErrorEnvelope
	require.NoError(t, json.Unmarshal(data, &got),
		"--json error must be parseable JSON; got %q", string(data))
	return got
}

// RequireCLIError asserts that err is a *Error with the given exit code and
// returns it for further code/message inspection by the caller.
func RequireCLIError(t *testing.T, err error, expectedCode int) *cli.Error {
	t.Helper()
	require.Error(t, err)
	var ce *cli.Error
	require.ErrorAs(t, err, &ce)
	require.NotNil(t, ce)
	assert.Equal(t, expectedCode, ce.ExitCode)
	return ce
}

// linkPeerTest mirrors api.LinkPeer for test decoding.
type linkPeerTest struct {
	UID     string `json:"uid"`
	ShortID string `json:"short_id"`
}

// IssueResponse is the part of an issue response that tests check.
type IssueResponse struct {
	Issue struct {
		ID       int64   `json:"id"`
		ShortID  string  `json:"short_id"`
		UID      string  `json:"uid"`
		Title    string  `json:"title"`
		Body     string  `json:"body"`
		Owner    *string `json:"owner"`
		Priority *int64  `json:"priority"`
		Status   string  `json:"status"`
	} `json:"issue"`
	Labels []struct {
		Label string `json:"label"`
	} `json:"labels"`
	Links []struct {
		Type string       `json:"type"`
		From linkPeerTest `json:"from"`
		To   linkPeerTest `json:"to"`
	} `json:"links"`
	Comments []struct {
		Teammate string `json:"teammate"`
		UID      string `json:"uid"`
		Author   string `json:"author"`
		Body     string `json:"body"`
	} `json:"comments"`
}

// FetchIssueViaHTTPWithComments is FetchIssueViaHTTP — it already returns the
// Comments field on IssueResponse — kept as a named alias so tests reading
// comments document their intent and survive future shape changes.
func FetchIssueViaHTTPWithComments(t *testing.T, env *testenv.Env, pid int64, ref string) IssueResponse {
	t.Helper()
	return FetchIssueViaHTTP(t, env, pid, ref)
}

// AsyncCLI wraps a long-running cobra command executing in a background
// goroutine. Use AwaitOutput to poll the captured stdout/stderr for expected
// substrings and stop to cancel the derived context and wait for completion.
type AsyncCLI struct {
	buf    *testenv.SyncBuffer
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// StartAsyncCLI builds a fresh root command with args, attaches a buffer to
// stdout/stderr, and runs Execute in a background goroutine under a context
// derived from ctx. ResetFlags is applied. Callers stop it via stop().
//
//nolint:revive // test helper: t *testing.T conventionally precedes ctx.
func StartAsyncCLI(t *testing.T, ctx context.Context, args ...string) *AsyncCLI {
	t.Helper()
	ResetFlags(t)
	derived, cancel := context.WithCancel(ctx)
	cmd := NewRootCmd()
	buf := &testenv.SyncBuffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs(args)
	cmd.SetContext(derived)
	a := &AsyncCLI{buf: buf, cancel: cancel}
	a.wg.Go(func() {
		_ = cmd.Execute()
	})
	return a
}

// AwaitOutput polls the snapshot until predicate returns true or timeout
// expires. Returns the final snapshot in either case so callers can assert on
// the captured output.
func (a *AsyncCLI) AwaitOutput(predicate func(string) bool, timeout time.Duration) string {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if predicate(a.buf.String()) {
			break
		}
		//nolint:kennlint // sleeptest: The command writes to a buffer and sends no signal.
		time.Sleep(50 * time.Millisecond)
	}
	return a.buf.String()
}

// Stop cancels the derived context and waits for Execute to return.
func (a *AsyncCLI) Stop() {
	a.cancel()
	a.wg.Wait()
}

// FetchIssueViaHTTP reads an issue.
func FetchIssueViaHTTP(t *testing.T, env *testenv.Env, pid int64, ref string) IssueResponse {
	t.Helper()
	resp, err := apiClient(t, env.URL).ShowIssueWithResponse(t.Context(), &generated.ShowIssueRequestOptions{
		PathParams: &generated.ShowIssuePath{ProjectID: pid, Ref: ref},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	var out IssueResponse
	require.NoError(t, json.Unmarshal(resp.Body, &out))
	return out
}

// ExtraFailWriter refuses every write.
type ExtraFailWriter struct{}

// Write returns io.ErrClosedPipe.
func (ExtraFailWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// ExecuteAgentHook runs a command the way an agent runs a hook, with input on
// stdin.
func ExecuteAgentHook(t *testing.T, input io.Reader, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	ResetFlags(t)
	return ExecuteAgentHookRoot(t, NewRootCmd(), input, args...)
}

// ExecuteAgentHookRoot is ExecuteAgentHook for a command that the caller
// built.
func ExecuteAgentHookRoot(t *testing.T, cmd *cobra.Command, input io.Reader, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, diagnostic bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&diagnostic)
	cmd.SetIn(input)
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(t.Context())
	if err != nil {
		cli.EmitRootError(&diagnostic, cmd, args, err, cli.RunEEntered)
	}
	return out.String(), diagnostic.String(), err
}

// RunAttnHook runs the real hidden command against env's live daemon. The
// launcher project directory, rather than hook stdin or process cwd, anchors
// normal workspace/project resolution.
func RunAttnHook(t *testing.T, env *testenv.Env, dir string, args ...string) error {
	t.Helper()
	ResetFlags(t)
	t.Setenv("CLAUDE_PROJECT_DIR", dir)
	cmd := NewRootCmd()
	var buf strings.Builder
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs(args)
	cmd.SetContext(ContextWithBaseURL(t.Context(), env.URL))
	return cmd.Execute()
}

// ResetRunEEntered restores the package-level sentinel via t.Cleanup so tests
// don't leak state across the shuffled order.
func ResetRunEEntered(t *testing.T) {
	t.Helper()
	saved := cli.RunEEntered
	cli.RunEEntered = false
	t.Cleanup(func() { cli.RunEEntered = saved })
}

// UntrustedWebConfig is a config.toml that the daemon refuses.
const UntrustedWebConfig = "[web]\npublic_origin = \"http://daemon.example\"\n"

// ExecuteRootCaptureWithInput runs a command with stdin as its input and
// returns its output.
func ExecuteRootCaptureWithInput(ctx context.Context, t *testing.T, stdin string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	ResetFlags(t)
	cmd := NewRootCmd()
	var so, se bytes.Buffer
	cmd.SetOut(&so)
	cmd.SetErr(&se)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	cmd.SetContext(ctx)
	err = cmd.Execute()
	if err != nil {
		cli.EmitRootError(&se, cmd, args, err, cli.RunEEntered)
	}
	return so.String(), se.String(), err
}

// FindCommand returns the command a fresh root would run for path, with flags reset.
func FindCommand(t *testing.T, path ...string) *cobra.Command {
	t.Helper()
	ResetFlags(t)
	cmd, _, err := NewRootCmd().Find(path)
	require.NoError(t, err)
	return cmd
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

// RoundTripFunc adapts a function to http.RoundTripper.
type RoundTripFunc func(*http.Request) (*http.Response, error)

// RoundTrip calls the function.
func (fn RoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

// WriteStringFile is a test-only helper for building --body-file fixtures.
func WriteStringFile(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
}

// HTTPDoJSON sends a request body, returns (status, response body bytes).
func HTTPDoJSON(ctx context.Context, client *http.Client, method, url string, body any) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		bs, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(bs)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rdr) //nolint:gosec // daemon targets come from trusted routing; external refs are path-escaped
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	//nolint:gosec // G107: callers in cmd/kata/* always pass daemon-local URLs; this helper is package-internal.
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	bs, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, bs, nil
}

// HTTPDoJSONHeaders sends a JSON request with extra headers and returns the
// status and body.
func HTTPDoJSONHeaders(ctx context.Context, client *http.Client, method, path string, body any, headers map[string]string) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		bs, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(bs)
	}
	req, err := http.NewRequestWithContext(ctx, method, path, rdr) //nolint:gosec // daemon targets come from trusted routing; external refs are path-escaped
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req) //nolint:gosec // daemon-local URL, same as httpDoJSON.
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	bs, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, bs, nil
}

// RunAtTerminal runs kata in dir as a person at a terminal typing input.
func RunAtTerminal(t *testing.T, env *testenv.Env, dir, input string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	StubIsTTY(t, true)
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
	ResetFlags(t)
	stdoutPath := filepath.Join(t.TempDir(), "stdout")
	out, err := os.Create(stdoutPath) //nolint:gosec // test-controlled path
	require.NoError(t, err)
	defer func() { _ = out.Close() }()
	stderrPath := filepath.Join(t.TempDir(), "stderr")
	errFile, err := os.Create(stderrPath) //nolint:gosec // test-controlled path
	require.NoError(t, err)
	defer func() { _ = errFile.Close() }()
	cmd := NewRootCmd()
	cmd.SetIn(stdin)
	cmd.SetOut(out)
	cmd.SetErr(errFile)
	cmd.SetArgs(append([]string{"--workspace", dir}, args...))
	ctx := t.Context()
	if env != nil {
		ctx = ContextWithBaseURL(ctx, env.URL)
	}
	cmd.SetContext(ctx)
	runErr := cmd.Execute()
	bs, readErr := os.ReadFile(stdoutPath) //nolint:gosec // test-controlled path
	require.NoError(t, readErr)
	es, readErr := os.ReadFile(stderrPath) //nolint:gosec // test-controlled path
	require.NoError(t, readErr)
	return string(bs), string(es), runErr
}

// ClearLocalEmbeddingsEnv isolates a test from the embedding settings of the
// machine and returns the new home folder.
func ClearLocalEmbeddingsEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, key := range []string{"KATA_SEARCH_EMBEDDINGS_API", "KATA_SEARCH_EMBEDDINGS_BASE_URL", "KATA_SEARCH_EMBEDDINGS_MODEL", "KATA_SEARCH_EMBEDDINGS_DIMS", "KATA_SEARCH_EMBEDDINGS_API_KEY_FILE", "KATA_SEARCH_EMBEDDINGS_DOCUMENT_PREFIX", "KATA_SEARCH_EMBEDDINGS_DOCUMENT_SUFFIX", "KATA_SEARCH_EMBEDDINGS_QUERY_PREFIX", "KATA_SEARCH_EMBEDDINGS_QUERY_SUFFIX", "KATA_SEARCH_EMBEDDINGS_REQUEST_DIMENSIONS"} {
		t.Setenv(key, "")
	}
	return home
}

// WritePrivateCredentialFixture writes a credential file with the owner-only
// access that kata requires.
func WritePrivateCredentialFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil { //nolint:gosec // G302: the key file rules refuse group-writable folders
		t.Fatal(err)
	}
	file, err := safefileio.CreatePrivateFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(contents); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

// StubVersionInfo overrides the exported version.* package variables for
// the duration of the test so the version command produces a deterministic
// output regardless of how the test binary was built.
func StubVersionInfo(t *testing.T, ver, commit, built string) {
	t.Helper()
	origVer, origCommit, origBuilt := version.Version, version.Commit, version.BuildDate
	version.Version, version.Commit, version.BuildDate = ver, commit, built
	t.Cleanup(func() {
		version.Version, version.Commit, version.BuildDate = origVer, origCommit, origBuilt
	})
}

// StubDistribution sets how this build was distributed until the test ends.
func StubDistribution(t *testing.T, distribution string) {
	t.Helper()
	orig := version.Distribution
	version.Distribution = distribution
	t.Cleanup(func() { version.Distribution = orig })
}

// DeploymentHome creates an owner-only KATA_HOME and clears the settings that
// would override it.
func DeploymentHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	// umask 002 makes temp dirs group-writable, which the key file rules refuse.
	require.NoError(t, os.Chmod(home, 0o700)) //nolint:gosec // G302: a directory needs its execute bit
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DB", filepath.Join(home, "kata.db"))
	for _, name := range []string{"KATA_DSN", "KATA_SERVER", "KATA_AUTH_TOKEN", "KATA_AUTH_TOKEN_FILE", "KATA_AUTOSTART", "KATA_LISTEN", "KATA_WEB_LISTEN", "KATA_WEB_PUBLIC_ORIGIN", "KATA_MCP_ENABLED", "KATA_MCP_ACTOR", "KATA_MCP_PROJECTS", "KATA_MCP_STARTUP_SECTIONS", "KATA_MCP_TOKEN_FILE", "PORT", "KATA_ALLOW_UNAUTHENTICATED_PRIVATE_NETWORK_WRITES"} {
		t.Setenv(name, "")
	}
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "1")
	return home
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

// WriteActiveExportProfile writes a config whose active daemon is a local
// profile.
func WriteActiveExportProfile(t *testing.T, home, profileHome, uid string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf(`active_daemon = "work"
[[daemon]]
name = "work"
local = true
home = %q
instance_uid = %q
`, profileHome, uid)), 0600))
}

// ErrCLISearchWrite is the error that CLISearchErrorWriter returns.
var ErrCLISearchWrite = errors.New("fixture output failure")

// CLISearchErrorWriter is a writer that always fails with ErrCLISearchWrite.
type CLISearchErrorWriter struct{}

// Write fails.
func (CLISearchErrorWriter) Write([]byte) (int, error) { return 0, ErrCLISearchWrite }
