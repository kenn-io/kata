package issuecmd

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
)

func TestCreateRequestError(t *testing.T) {
	timeoutErr := &url.Error{
		Op:  http.MethodPost,
		URL: "https://daemon.example/api/v1/projects/7/issues",
		Err: context.DeadlineExceeded,
	}

	got := createRequestError(timeoutErr, false)
	var cliErr *cli.Error
	require.ErrorAs(t, got, &cliErr)
	assert.Equal(t, cli.KindInternal, cliErr.Kind)
	assert.Equal(t, "create_outcome_unknown", cliErr.Code)
	assert.Equal(t, cli.ExitInternal, cliErr.ExitCode)
	assert.Contains(t, cliErr.Message, "timed out")
	assert.Contains(t, cliErr.Message, "check whether the issue was created")
	assert.Contains(t, cliErr.Message, "--force-new")
	assert.NotContains(t, cliErr.Message, "daemon.example")

	forceGot := createRequestError(timeoutErr, true)
	var forceErr *cli.Error
	require.ErrorAs(t, forceGot, &forceErr)
	assert.Equal(t, "create_outcome_unknown", forceErr.Code)
	assert.Contains(t, forceErr.Message, "check whether the issue was created")
	assert.NotContains(t, forceErr.Message, "--force-new")
	assert.NotContains(t, forceErr.Message, "daemon.example")

	clientTimeoutErr := &url.Error{
		Op:  http.MethodPost,
		URL: "https://daemon.example/api/v1/projects/7/issues",
		Err: &net.DNSError{IsTimeout: true},
	}
	clientTimeoutGot := createRequestError(clientTimeoutErr, false)
	var clientTimeoutCLIError *cli.Error
	require.ErrorAs(t, clientTimeoutGot, &clientTimeoutCLIError)
	assert.Equal(t, "create_outcome_unknown", clientTimeoutCLIError.Code)
	assert.Contains(t, clientTimeoutCLIError.Message, "check whether the issue was created")
	assert.NotContains(t, clientTimeoutCLIError.Message, "daemon.example")

	selectedTimeout := &cli.DaemonTransportError{
		SelectedOrigin:      "http://kata.invalid",
		UnixSocket:          true,
		Method:              http.MethodPost,
		Phase:               "headers",
		PossiblyTransmitted: true,
		Cause:               context.DeadlineExceeded,
	}
	selectedGot := createRequestError(selectedTimeout, false)
	var selectedCLIError *cli.Error
	require.ErrorAs(t, selectedGot, &selectedCLIError)
	assert.Equal(t, cli.KindDaemonUnavail, selectedCLIError.Kind)
	assert.Equal(t, "create_outcome_unknown", selectedCLIError.Code)
	assert.Equal(t, cli.ExitDaemonUnavail, selectedCLIError.ExitCode)
	assert.Contains(t, selectedCLIError.Message, "check whether the issue was created")
	assert.NotContains(t, selectedCLIError.Message, "kata.invalid")

	otherErr := errors.New("connection refused")
	assert.Same(t, otherErr, createRequestError(otherErr, false))
}

func TestCreateRequestErrorConnectionDropped(t *testing.T) {
	dropped := &url.Error{Op: http.MethodPost, URL: "https://daemon.example/issues", Err: io.EOF}
	got := createRequestError(dropped, false)
	var cliErr *cli.Error
	require.ErrorAs(t, got, &cliErr)
	assert.Equal(t, "create_outcome_unknown", cliErr.Code)
	assert.Contains(t, cliErr.Message, "connection dropped")

}

func TestCreateRequestErrorCanceled(t *testing.T) {
	canceledErr := &url.Error{
		Op:  http.MethodPost,
		URL: "https://daemon.example/api/v1/projects/7/issues",
		Err: context.Canceled,
	}

	got := createRequestError(canceledErr, false)
	var cliErr *cli.Error
	require.ErrorAs(t, got, &cliErr)
	assert.Equal(t, cli.KindInternal, cliErr.Kind)
	assert.Equal(t, "create_outcome_unknown", cliErr.Code)
	assert.Equal(t, cli.ExitInternal, cliErr.ExitCode)
	assert.Contains(t, cliErr.Message, "canceled")
	assert.Contains(t, cliErr.Message, "check whether the issue was created")
	assert.Contains(t, cliErr.Message, "--force-new")
	assert.NotContains(t, cliErr.Message, "timed out")
	assert.NotContains(t, cliErr.Message, "daemon.example")

	forceGot := createRequestError(canceledErr, true)
	var forceErr *cli.Error
	require.ErrorAs(t, forceGot, &forceErr)
	assert.Equal(t, "create_outcome_unknown", forceErr.Code)
	assert.Contains(t, forceErr.Message, "canceled")
	assert.Contains(t, forceErr.Message, "check whether the issue was created")
	assert.NotContains(t, forceErr.Message, "--force-new")
	assert.NotContains(t, forceErr.Message, "timed out")
	assert.NotContains(t, forceErr.Message, "daemon.example")
}

func TestCreateCanceledClassificationAtCommandBoundary(t *testing.T) {
	createHit := make(chan struct{}, 1)
	server := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/resolve":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"project":{"id":7,"name":"example-project"}}`)
		case "/api/v1/projects/7/issues":
			select {
			case createHit <- struct{}{}:
			default:
			}
			// The server notices a client disconnect only after the body is read.
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	ctx, cancel := context.WithCancel(clitest.ContextWithBaseURL(t.Context(), server.URL))
	t.Cleanup(cancel)
	go func() {
		<-createHit
		cancel()
	}()

	_, _, err := clitest.ExecuteRootCapture(t, ctx, "--workspace", t.TempDir(),
		"create", "example issue")
	cliErr := clitest.RequireCLIError(t, err, cli.ExitDaemonUnavail)
	assert.Equal(t, cli.KindDaemonUnavail, cliErr.Kind)
	assert.Equal(t, "create_outcome_unknown", cliErr.Code)
	assert.Contains(t, cliErr.Message, "canceled")
	assert.Contains(t, cliErr.Message, "check whether the issue was created")
	assert.NotContains(t, cliErr.Message, "timed out")
}

func TestCreateTimeoutClassificationAtCommandBoundary(t *testing.T) {
	previousTransport := http.DefaultTransport
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Start the timeout after sending, so slow command setup cannot turn
	// this unknown-outcome scenario into a pre-transmission failure.
	transport.ResponseHeaderTimeout = 100 * time.Millisecond //nolint:kennlint // deadlinetest: the handler withholds headers so the command must classify a transmitted request timeout
	http.DefaultTransport = transport
	t.Cleanup(func() {
		http.DefaultTransport = previousTransport
		transport.CloseIdleConnections()
	})

	server := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/projects/name:example-project/issues" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)

	run := func(t *testing.T, extra ...string) error {
		t.Helper()
		ctx := clitest.ContextWithBaseURL(t.Context(), server.URL)
		args := []string{"--workspace", t.TempDir(), "--project", "example-project", "create", "example issue"}
		args = append(args, extra...)
		_, _, err := clitest.ExecuteRootCapture(t, ctx, args...)
		return err
	}

	t.Run("normal create reports unknown outcome", func(t *testing.T) {
		cliErr := clitest.RequireCLIError(t, run(t), cli.ExitDaemonUnavail)
		assert.Equal(t, cli.KindDaemonUnavail, cliErr.Kind)
		assert.Equal(t, "create_outcome_unknown", cliErr.Code)
	})

	t.Run("force new reports unknown outcome without retry advice", func(t *testing.T) {
		cliErr := clitest.RequireCLIError(t, run(t, "--force-new"), cli.ExitDaemonUnavail)
		assert.Equal(t, cli.KindDaemonUnavail, cliErr.Kind)
		assert.Equal(t, "create_outcome_unknown", cliErr.Code)
		assert.NotContains(t, cliErr.Message, "--force-new")
	})
}

func TestCreateResponseBodyCutClassificationAtCommandBoundary(t *testing.T) {
	server := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/resolve":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"project":{"id":7,"name":"example-project"}}`)
		case "/api/v1/projects/7/issues":
			_, _ = io.Copy(io.Discard, r.Body)
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
				return
			}
			conn, buf, err := hj.Hijack()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = buf.WriteString("HTTP/1.1 200 OK\r\n" +
				"Content-Type: application/json\r\n" +
				"Content-Length: 512\r\n\r\n" +
				`{"issue":{"short_id":"abc4","title":"example issue","status":"open"`)
			_ = buf.Flush()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	ctx := clitest.ContextWithBaseURL(t.Context(), server.URL)
	_, _, err := clitest.ExecuteRootCapture(t, ctx, "--workspace", t.TempDir(),
		"create", "example issue")
	cliErr := clitest.RequireCLIError(t, err, cli.ExitDaemonUnavail)
	assert.Equal(t, cli.KindDaemonUnavail, cliErr.Kind)
	assert.Equal(t, "create_outcome_unknown", cliErr.Code)
	assert.Contains(t, cliErr.Message, "cut off")
	assert.Contains(t, cliErr.Message, "check whether the issue was created")
	assert.NotContains(t, cliErr.Message, "timed out")
}

func TestCreate_AgentOutput(t *testing.T) {
	env, dir := realdaemon.SetupCLIEnv(t)

	out := realdaemon.RunCLI(t, env, dir, "--agent", "create", "first issue")

	assert.Regexp(t, `(?m)^OK create \S+`, out)
	assert.Contains(t, out, `Issue: `)
	assert.Contains(t, out, `Status: open`)
}

// createPath takes a create in a bound folder. A create with links looks up the
// project first and uses its ID.
const createPath = "/api/v1/projects/name:" + fakeProjectName + "/issues"

func TestCreateOutput(t *testing.T) {
	created := fakeMutation(fakeIssue("abc4", "fix login"))
	reused := fakeMutation(fakeIssue("abc4", "fix login"))
	reused.Body.Event, reused.Body.OriginalEvent = nil, reused.Body.Event
	reused.Body.Changed, reused.Body.Reused = false, true
	const summary = " links: +parent aaa1, +blocks bbb2"
	for _, tc := range []struct {
		name     string
		response api.MutationResponse
		args     []string
		want     string
	}{
		{"human", created, nil, "abc4 fix login [open]" + summary + "\n"},
		{"quiet", created, []string{"--quiet"}, "abc4\n"},
		{"agent", created, []string{"--agent"}, "OK create abc4\nIssue: abc4 \"fix login\"\nStatus: open\n"},
		// A reused issue got no links from this call, so none are reported.
		{"human reused", reused, nil, "abc4 fix login [open]\n"},
		{"quiet reused", reused, []string{"--quiet"}, "abc4\n"},
		{"agent reused", reused, []string{"--agent"}, "OK create abc4 reused=true changed=false\nIssue: abc4 \"fix login\"\nStatus: open\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.Respond("POST "+fakeProjectPath+"/issues", tc.response)
			assert.Equal(t, tc.want, d.Output(append(tc.args, "create", "fix login", "--parent", "aaa1", "--blocks", "bbb2", "--idempotency-key", "K1")...))
			assert.Equal(t, "K1", d.Request("POST", fakeProjectPath+"/issues").Header.Get("Idempotency-Key"))
		})
	}
}

func TestCreateSendsEveryField(t *testing.T) {
	type link = map[string]any
	for _, tc := range []struct {
		name string
		args []string
		path string
		want map[string]any
		echo string
	}{
		{"title only", nil, createPath, nil, ""},
		{"force new", []string{"--force-new"}, createPath, map[string]any{"force_new": true}, ""},
		{
			"labels, owner and body", []string{"--label", "bug", "--label", "needs-review", "--owner", "alice", "--body", "details"}, createPath,
			map[string]any{"labels": []any{"bug", "needs-review"}, "owner": "alice", "body": "details"}, "",
		},
		{
			// --blocked-by is the same link type as --blocks, in the other direction.
			"links", []string{"--parent", "aaa1", "--blocks", "bbb2", "--blocked-by", "ccc3", "--related", "ddd4"}, fakeProjectPath + "/issues",
			map[string]any{"links": []any{
				link{"type": "parent", "to_ref": "aaa1"},
				link{"type": "blocks", "to_ref": "bbb2"},
				link{"type": "blocks", "to_ref": "ccc3", "incoming": true},
				link{"type": "related", "to_ref": "ddd4"},
			}},
			" links: +parent aaa1, +blocks bbb2, +blocked_by ccc3, +related ddd4",
		},
		{
			"link to another project", []string{"--blocks", "spoke-project#bbb2"}, fakeProjectPath + "/issues",
			map[string]any{"links": []any{link{"type": "blocks", "to_ref": "spoke-project#bbb2"}}},
			" links: +blocks spoke-project#bbb2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.Respond("POST "+tc.path, fakeMutation(fakeIssue("abc4", "fix login")))
			assert.Equal(t, "abc4 fix login [open]"+tc.echo+"\n", d.Output(append([]string{"--as", "tester", "create", "fix login"}, tc.args...)...))
			request := d.Request("POST", tc.path)
			assert.Empty(t, request.Header.Values("Idempotency-Key"))
			var body map[string]any
			request.Decode(t, &body)
			want := map[string]any{"actor": "tester", "title": "fix login", "body": ""}
			maps.Copy(want, tc.want)
			assert.Equal(t, want, body)
		})
	}
}

func TestCreate_ConflictReportsExistingIssues(t *testing.T) {
	candidate := func(ref, status string, reason *string) api.LookalikeCandidate {
		return api.LookalikeCandidate{
			UID: "01HZNQ7VFPK1XGD8R5MABC" + ref, ShortID: ref, QualifiedID: "example-project#" + ref, Title: "fix login crash", Status: status,
			ClosedReason: reason, Score: 0.9, Metadata: "{}", Labels: []string{},
		}
	}
	const (
		one           = "1 existing issue matches this title"
		two           = "2 existing issues match this title"
		mismatch      = "the key was used for a different create"
		duplicateHint = "comment on an existing issue, or pass --force-new to create anyway"
		mismatchHint  = "use a fresh --idempotency-key, or repeat the original create exactly"
	)
	duplicates := func(message string, candidates ...api.LookalikeCandidate) api.ErrorBody {
		return api.ErrorBody{Code: "duplicate_candidates", Message: message, Hint: duplicateHint, Data: api.JSONMap{"candidates": candidates}}
	}
	for _, tc := range []struct {
		name         string
		body         api.ErrorBody
		human, agent string // the message with its refs
	}{
		{
			"idempotency mismatch",
			api.ErrorBody{Code: "idempotency_mismatch", Message: mismatch, Hint: mismatchHint, Data: api.JSONMap{"uid": "01HZNQ7VFPK1XGD8R5MABCaaa1", "short_id": "aaa1", "qualified_id": "example-project#aaa1"}},
			mismatch, mismatch + " (example-project#aaa1)",
		},
		{
			"one open", duplicates(one, candidate("aaa1", "open", nil)),
			one + " (example-project#aaa1 (open))", one + " (example-project#aaa1 (open))",
		},
		{
			"two open", duplicates(two, candidate("aaa1", "open", nil), candidate("bbb2", "open", nil)),
			two + " (example-project#aaa1 (open), example-project#bbb2 (open))", two + " (example-project#aaa1 (open), example-project#bbb2 (open))",
		},
		{
			"one closed", duplicates(one, candidate("aaa1", "closed", new("done"))),
			one + " (example-project#aaa1 (closed: done))", one + " (example-project#aaa1 (closed: done))",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.RespondStatus("POST "+createPath, http.StatusConflict, api.ErrorEnvelope{Status: http.StatusConflict, Error: tc.body})
			run := func(format string) string {
				stdout, stderr, err := clitest.ExecuteRootCapture(t, d.Context(), "create", "fix login crash", "--format", format)
				assert.Equal(t, tc.body.Code, clitest.RequireCLIError(t, err, cli.ExitConflict).Code)
				assert.Empty(t, stdout)
				return stderr
			}
			assert.Equal(t, "kata: "+tc.human+"\nhint: "+tc.body.Hint+"\n", run("human"))
			assert.Equal(t, "ERR create conflict: "+tc.agent+"\nHint: "+tc.body.Hint+"\n", run("agent"))

			var got struct {
				Error struct {
					Data jsontext.Value `json:"data"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(run("json")), &got))
			data, err := json.Marshal(tc.body.Data)
			require.NoError(t, err)
			assert.JSONEq(t, string(data), string(got.Error.Data))
		})
	}
}

// TestResolveProjectID_PropagatesParseError guards against a malformed
// .kata.toml silently falling through to a start_path request. In
// remote-client mode the daemon cannot stat the client path, so the
// failure mode would be a confusing "stat: no such file" instead of
// the actual "broken .kata.toml" the user can fix. The fix-it error
// must surface client-side without ever calling the daemon.
func TestResolveProjectID_PropagatesParseError(t *testing.T) {
	clitest.ResetFlags(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.toml"), //nolint:gosec // test fixture mode matches production
		[]byte("not = valid = toml ==="), 0o644))

	var called atomic.Int32
	srv := clitest.NewMemoryServer(t, http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		called.Add(1)
	}))
	t.Cleanup(srv.Close)

	_, err := cli.ResolveProjectID(t.Context(), srv.URL, dir)
	require.Error(t, err)
	assert.Zero(t, called.Load(), "client must reject parse errors before reaching the daemon")
}

// TestResolveProjectID_FallsBackOnMissingConfig confirms the missing
// case still works: when no .kata.toml exists, the request goes
// through with start_path so the daemon can resolve via its own
// filesystem walk (local-mode behavior).
func TestResolveProjectID_FallsBackOnMissingConfig(t *testing.T) {
	clitest.ResetFlags(t)
	dir := t.TempDir() // no .kata.toml

	var got map[string]any
	srv := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bs, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(bs, &got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"project":{"id":42}}`))
	}))
	t.Cleanup(srv.Close)

	id, err := cli.ResolveProjectID(t.Context(), srv.URL, dir)
	require.NoError(t, err)
	assert.EqualValues(t, 42, id)
	assert.Equal(t, dir, got["start_path"])
	_, hasName := got["name"]
	assert.False(t, hasName, "no .kata.toml means no project name in the request")
}

// TestResolveProjectID_SendsNameAndAliasForWorkspaceConfig is the
// regression coverage for issue #35: when .kata.toml is readable, the
// client must derive {name, alias} locally and send a path-free
// request. The daemon's alias-first repair runs against the supplied
// alias, not against a daemon-side filesystem walk that fails on
// remote clients (the bug 12ced3a introduced by collapsing the
// project_identity branch into the always-start_path fallthrough).
func TestResolveProjectID_SendsNameAndAliasForWorkspaceConfig(t *testing.T) {
	clitest.ResetFlags(t)
	dir := t.TempDir()
	writeGitDir(t, dir)
	require.NoError(t, config.WriteProjectConfig(dir, "project-name"))

	var got map[string]any
	srv := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bs, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(bs, &got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"project":{"id":42,"name":"project-name"}}`))
	}))
	t.Cleanup(srv.Close)

	id, err := cli.ResolveProjectID(t.Context(), srv.URL, dir)
	require.NoError(t, err)
	assert.EqualValues(t, 42, id)
	assert.Equal(t, "project-name", got["name"], "name from .kata.toml must be sent")
	alias, ok := got["alias"].(map[string]any)
	require.True(t, ok, "alias must be sent alongside name so daemon can do alias-first repair")
	assert.NotEmpty(t, alias["identity"])
	assert.NotEmpty(t, alias["kind"])
	_, hasStartPath := got["start_path"]
	assert.False(t, hasStartPath, "request must be path-free so remote daemons can resolve without stat'ing client paths")
}

// TestResolveProjectID_SendsAliasOnlyForGitWorkspaceWithoutKataToml
// covers the case where the workspace has a git root but no
// .kata.toml: the client sends alias metadata alone. The daemon must
// not derive a project name from the git remote and create-by-
// convention (resolve is strict; init owns that path).
func TestResolveProjectID_SendsAliasOnlyForGitWorkspaceWithoutKataToml(t *testing.T) {
	clitest.ResetFlags(t)
	dir := t.TempDir()
	writeGitDir(t, dir)

	var got map[string]any
	srv := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bs, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(bs, &got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"project":{"id":42,"name":"x"}}`))
	}))
	t.Cleanup(srv.Close)

	_, err := cli.ResolveProjectID(t.Context(), srv.URL, dir)
	require.NoError(t, err)
	alias, ok := got["alias"].(map[string]any)
	require.True(t, ok, "git workspace must yield an alias even without .kata.toml")
	assert.NotEmpty(t, alias["identity"])
	_, hasName := got["name"]
	assert.False(t, hasName, "resolve must not derive a project name from git remote (init owns by-convention)")
	_, hasStartPath := got["start_path"]
	assert.False(t, hasStartPath)
}

// TestResolveProjectID_ExplicitProjectFlagSendsNameOnly covers the
// --project override: when the caller targets a project explicitly,
// alias-first repair must not run (it could redirect away from the
// caller's chosen project). Name-only is the strict-target contract.
func TestResolveProjectID_ExplicitProjectFlagSendsNameOnly(t *testing.T) {
	clitest.ResetFlags(t)
	dir := t.TempDir()
	writeGitDir(t, dir)
	require.NoError(t, config.WriteProjectConfig(dir, "in-toml"))

	cli.Flags.Project = "explicit"

	var got map[string]any
	srv := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bs, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(bs, &got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"project":{"id":42,"name":"explicit"}}`))
	}))
	t.Cleanup(srv.Close)

	_, err := cli.ResolveProjectID(t.Context(), srv.URL, dir)
	require.NoError(t, err)
	assert.Equal(t, "explicit", got["name"])
	_, hasAlias := got["alias"]
	assert.False(t, hasAlias, "--project must send name only — no alias-first repair")
	_, hasStartPath := got["start_path"]
	assert.False(t, hasStartPath)
}

// TestResolveProjectID_RewritesStaleKataToml mirrors what the daemon
// used to do in resolveByKataToml: when the canonical project name on
// the daemon differs from the local .kata.toml (project was renamed
// daemon-side), the client rewrites the file to the canonical name.
// In remote-client mode the daemon cannot reach the client's
// filesystem, so this repair must happen on the client.
func TestResolveProjectID_RewritesStaleKataToml(t *testing.T) {
	for _, symlink := range []bool{false, true} {
		name := "regular"
		if symlink {
			name = "symlink"
		}
		t.Run(name, func(t *testing.T) {
			clitest.ResetFlags(t)
			dir := t.TempDir()
			writeGitDir(t, dir)
			require.NoError(t, config.WriteProjectConfig(dir, "stale-name"))
			if symlink {
				path := filepath.Join(dir, config.ProjectConfigFilename)
				require.NoError(t, os.Rename(path, filepath.Join(dir, "binding.toml")))
				if err := os.Symlink("binding.toml", path); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			}
			srv := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"project":{"id":42,"name":"canonical-name"}}`))
			}))
			t.Cleanup(srv.Close)
			_, err := cli.ResolveProjectID(t.Context(), srv.URL, dir)
			require.NoError(t, err)
			cfg, _, err := config.FindProjectConfig(dir)
			require.NoError(t, err)
			assert.Equal(t, "canonical-name", cfg.Project.Name)
		})
	}
}

// GH #640: capture the wire body so absent priority is distinct from zero.
func TestCreateDefaultPriorityRequest(t *testing.T) {
	cases := []struct {
		name, config string
		args         []string
		want         *int64
	}{
		{name: "missing config"},
		{name: "default zero", config: "[create]\ndefault_priority = 0", want: new(int64(0))},
		{name: "default three", config: "[create]\ndefault_priority = 3", want: new(int64(3))},
		{name: "explicit zero", config: "[create]\ndefault_priority = 3", args: []string{"--priority", "0"}, want: new(int64(0))},
		{name: "explicit none", config: "[create]\ndefault_priority = 3", args: []string{"--priority", "none"}},
		{name: "none without default", args: []string{"--priority", "none"}},
		{name: "none ignores invalid default", config: "[create]\ndefault_priority = 'invalid'", args: []string{"--priority", "none"}},
		{name: "ignore invalid default", config: "[create]\ndefault_priority = 'invalid'", args: []string{"--priority", "2"}, want: new(int64(2))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := clitest.SetupKataEnv(t)
			if tc.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.config), 0o600))
			}
			var body map[string]json.RawMessage
			server := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/projects/resolve":
					_, _ = io.WriteString(w, `{"project":{"id":7,"name":"example-project"}}`)
				case "/api/v1/projects/7/issues":
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					_, _ = io.WriteString(w, `{"issue":{"short_id":"abc4","title":"example issue","status":"open"}}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			ctx := clitest.ContextWithBaseURL(t.Context(), server.URL)
			args := append([]string{"--workspace", t.TempDir(), "--json", "create", "example issue"}, tc.args...)
			_, _, err := clitest.ExecuteRootCapture(t, ctx, args...)
			require.NoError(t, err)
			require.NotNil(t, body, "create must send a request")
			raw, present := body["priority"]
			if tc.want == nil {
				assert.False(t, present, "unset priority must be omitted")
				return
			}
			require.True(t, present)
			var got *int64
			require.NoError(t, json.Unmarshal(raw, &got))
			require.NotNil(t, got, "priority must have a value")
			assert.Equal(t, *tc.want, *got)
		})
	}
}

func TestCreateDefaultPriorityValidationBeforeNetwork(t *testing.T) {
	for _, tc := range []struct {
		name, config, wantErr string
		directory             bool
	}{
		{name: "invalid default", config: "[create]\ndefault_priority = 5", wantErr: "create.default_priority"},
		{name: "config is directory", directory: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := clitest.SetupKataEnv(t)
			path := filepath.Join(home, "config.toml")
			if tc.directory {
				require.NoError(t, os.Mkdir(path, 0o700))
			} else {
				require.NoError(t, os.WriteFile(path, []byte(tc.config), 0o600))
			}
			var requests atomic.Int64
			server := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				http.Error(w, "unexpected request", http.StatusInternalServerError)
			}))
			t.Cleanup(server.Close)
			args := []string{"--workspace", t.TempDir(), "create", "example issue"}
			_, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL), args...)
			if tc.directory {
				assert.Equal(t, cli.ExitInternal, cli.ExitCodeForErr(err, true))
				var pathErr *os.PathError
				require.ErrorAs(t, err, &pathErr)
				assert.Equal(t, path, pathErr.Path)
			} else {
				cliErr := clitest.RequireCLIError(t, err, cli.ExitValidation)
				assert.Contains(t, cliErr.Message, tc.wantErr)
			}
			assert.Zero(t, requests.Load())
		})
	}
}

// The fake daemon fails the test when invalid flags or an old daemon still lead
// to a create request.
func TestCreate_LookalikeFlagsNeedACurrentDaemon(t *testing.T) {
	for _, flag := range [][]string{{"--boilerplate-body"}, {"--lookalike-exclude-label", "kata-plan"}, {"--lookalikes", "report"}} {
		t.Run(flag[0], func(t *testing.T) {
			_, _, err := newBoundFakeDaemon(t, withAPIVersion("0.151.0")).Run(append([]string{"create", "fix login race"}, flag...)...)
			cliErr := clitest.RequireCLIError(t, err, cli.ExitValidation)
			assert.Equal(t, "daemon_api_too_old", cliErr.Code)
			assert.Contains(t, cliErr.Message, "requires daemon API 0.152.0")
		})
	}
}

func TestCreate_RejectsInvalidLookalikeFlags(t *testing.T) {
	for _, tc := range []struct {
		message string
		flags   []string
	}{
		{"--lookalikes must be report", []string{"--lookalikes", "list"}},
		{"--force-new and --lookalikes report are mutually exclusive", []string{"--lookalikes", "report", "--force-new"}},
	} {
		_, _, err := clitest.NewFakeDaemon(t).Run(append([]string{"create", "fix login race"}, tc.flags...)...)
		assert.Equal(t, tc.message, clitest.RequireCLIError(t, err, cli.ExitUsage).Message)
	}
}

func TestCreate_LookalikeOptions(t *testing.T) {
	d := newBoundFakeDaemon(t, withAPIVersion("0.152.0"))
	response := fakeMutation(fakeIssue("abc4", "fix login race"))
	response.Body.Lookalikes = []api.LookalikeCandidate{
		{ShortID: "aaa1", QualifiedID: "example-project#aaa1", Status: "open", Metadata: "{}"},
		{ShortID: "bbb2", QualifiedID: "example-project#bbb2", Status: "closed", ClosedReason: new("done"), Metadata: "{}"},
	}
	d.Respond("POST "+createPath, response)
	args := []string{
		"create", "fix login race", "--lookalikes", "report", "--boilerplate-body",
		"--lookalike-exclude-label", "kata-plan", "--lookalike-exclude-label", "wip",
	}

	assert.Equal(t, "abc4 fix login race [open]\nlook-alikes: example-project#aaa1 (open), example-project#bbb2 (closed: done)\n", d.Output(args...))
	var sent api.CreateIssueRequest
	d.Request("POST", createPath).Decode(t, &sent.Body)
	assert.Equal(t, "report", sent.Body.Lookalikes)
	assert.Equal(t, "ignore", sent.Body.LookalikeBody)
	assert.Equal(t, []string{"kata-plan", "wip"}, sent.Body.LookalikeExcludeLabels)

	assert.Equal(t, "OK create abc4\nIssue: abc4 \"fix login race\"\nStatus: open\n"+
		"Lookalike: example-project#aaa1 (open)\nLookalike: example-project#bbb2 (closed: done)\n", d.Output(append(args, "--agent")...))
}

// A daemon older than the look-alike fields sends no status, and a closed
// issue may carry no reason: the printed ref must stay readable in both cases.
func TestLookalikeForCLIString(t *testing.T) {
	candidate := cli.LookalikeForCLI{QualifiedID: "example-project#abc4"}
	assert.Equal(t, "example-project#abc4", candidate.String())
	candidate.Status = "closed"
	assert.Equal(t, "example-project#abc4 (closed)", candidate.String())
}
