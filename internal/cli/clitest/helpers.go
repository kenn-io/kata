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
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db/sqlitestore"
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
	resp, err := APIClient(t, baseURL).InitProjectWithResponse(t.Context(), &generated.InitProjectRequestOptions{
		Body: &generated.InitProjectBody{StartPath: &dir, Actor: &actor},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	return dir
}

// APIClient returns an API client for a test daemon that needs no token.
func APIClient(t *testing.T, baseURL string) *kataclient.Client {
	t.Helper()
	client, err := kataclient.NewWithHTTPClient(baseURL, http.DefaultClient)
	require.NoError(t, err)
	return client
}

// ResolvePIDViaHTTP calls POST /api/v1/projects/resolve with start_path and
// returns the resolved project ID.
func ResolvePIDViaHTTP(t *testing.T, baseURL, startPath string) int64 {
	t.Helper()
	resp, err := APIClient(t, baseURL).ResolveProjectWithResponse(t.Context(), &generated.ResolveProjectRequestOptions{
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

// CloseEvidenceLines returns the lines of a close output that list evidence.
func CloseEvidenceLines(out string) []string {
	var lines []string
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, "Evidence: ") {
			lines = append(lines, line)
		}
	}
	return lines
}

// IsolateCallerZone points both caller-zone sources at nothing so a test sees
// only the zone it sets itself, whatever the machine running it is set to.
func IsolateCallerZone(t *testing.T) {
	t.Helper()
	t.Setenv("TZ", "")
	require.NoError(t, os.Unsetenv("TZ"))
	prev := cli.LocaltimePath
	cli.LocaltimePath = filepath.Join(t.TempDir(), "no-localtime")
	t.Cleanup(func() { cli.LocaltimePath = prev })
}

// WaitSafetyNet is a --timeout that only a hanging kata wait reaches.
const WaitSafetyNet = "5s"

// ExecuteAttachmentCLI runs a docbank attachments command against the daemon
// at base.
func ExecuteAttachmentCLI(t *testing.T, base string, args ...string) (string, error) {
	return ExecuteAttachmentCLIWithRootFlags(t, base, nil, args...)
}

// ExecuteAttachmentCLIWithRootFlags is ExecuteAttachmentCLI with flags before
// the command.
func ExecuteAttachmentCLIWithRootFlags(t *testing.T, base string, rootFlags []string, args ...string) (string, error) {
	t.Helper()
	ResetFlags(t)
	cmd := NewRootCmd()
	var b bytes.Buffer
	cmd.SetOut(&b)
	cmd.SetErr(&b)
	cmd.SetContext(ContextWithBaseURL(t.Context(), base))
	commandArgs := append([]string(nil), rootFlags...)
	commandArgs = append(commandArgs, "--project", "spoke-project", "docbank", "attachments")
	cmd.SetArgs(append(commandArgs, args...))
	err := cmd.Execute()
	return b.String(), err
}
