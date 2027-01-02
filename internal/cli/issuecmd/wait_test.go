package issuecmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
)

func TestWaitClassifyFetchErr(t *testing.T) {
	cases := []struct {
		name          string
		err           error
		wantPermanent bool
	}{
		{
			name:          "not-found-4xx-is-permanent",
			err:           cli.APIErrFromBody(http.StatusNotFound, []byte(`{"error":{"code":"issue_not_found","message":"issue not found"}}`)),
			wantPermanent: true,
		},
		{
			name:          "bad-request-4xx-is-permanent",
			err:           cli.APIErrFromBody(http.StatusBadRequest, []byte(`{"error":{"code":"validation","message":"bad ref"}}`)),
			wantPermanent: true,
		},
		{
			name:          "unauthorized-401-is-permanent",
			err:           cli.APIErrFromBody(http.StatusUnauthorized, []byte(`{"error":{"code":"auth_required","message":"authentication required"}}`)),
			wantPermanent: true,
		},
		{
			name:          "forbidden-403-is-permanent",
			err:           cli.APIErrFromBody(http.StatusForbidden, []byte(`{"error":{"code":"token_invalid","message":"token invalid"}}`)),
			wantPermanent: true,
		},
		{
			name:          "server-5xx-is-transient",
			err:           cli.APIErrFromBody(http.StatusInternalServerError, []byte(`{"error":{"code":"internal","message":"boom"}}`)),
			wantPermanent: false,
		},
		{
			name:          "transport-error-is-transient",
			err:           errors.New("dial tcp 127.0.0.1:7777: connect: connection refused"),
			wantPermanent: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.wantPermanent, classifyFetchErr(c.err))
		})
	}
}

// --- target-state / join-mode table --------------------------------------

// waitStateTargets builds one target per state, named "a", "b", … Satisfied
// targets carry a result; abandoned targets carry their permanent error, so
// the accessors' outputs are distinguishable per state.
func waitStateTargets(states ...waitTargetState) []*waitTarget {
	names := []string{"a", "b", "c"}
	targets := make([]*waitTarget, 0, len(states))
	for i, state := range states {
		name := names[i]
		t := &waitTarget{arg: name, state: state}
		switch state {
		case targetSatisfied:
			t.result = waitResult{Ref: name, Reason: "closed"}
		case targetAbandoned:
			t.abandonErr = errors.New(name + " is gone")
		case targetPending:
		}
		targets = append(targets, t)
	}
	return targets
}

func waitResultRefs(results []waitResult) []string {
	out := []string{}
	for _, r := range results {
		out = append(out, r.Ref)
	}
	return out
}

func waitAbandonedRefs(abandoned []waitAbandoned) []string {
	out := []string{}
	for _, a := range abandoned {
		out = append(out, a.Ref)
	}
	return out
}

// TestWaitTargetStateAccessors pins every combination of the three-state
// target lifecycle against both join modes. The old done/abandoned bool pair
// could not express this table without constructing the invalid
// "done and abandoned" target.
func TestWaitTargetStateAccessors(t *testing.T) {
	cases := []struct {
		name          string
		states        []waitTargetState
		join          waitJoin
		wantComplete  bool
		wantPending   []string
		wantResults   []string
		wantAbandoned []string
		wantAllAband  bool
		wantFirstErr  string
	}{
		{
			name:   "all pending under all",
			states: []waitTargetState{targetPending, targetPending},
			join:   joinAll, wantComplete: false,
			wantPending: []string{"a", "b"}, wantResults: []string{}, wantAbandoned: []string{},
		},
		{
			name:   "one satisfied under all is incomplete",
			states: []waitTargetState{targetSatisfied, targetPending},
			join:   joinAll, wantComplete: false,
			wantPending: []string{"b"}, wantResults: []string{"a"}, wantAbandoned: []string{},
		},
		{
			name:   "one satisfied under any is complete",
			states: []waitTargetState{targetSatisfied, targetPending},
			join:   joinAny, wantComplete: true,
			wantPending: []string{"b"}, wantResults: []string{"a"}, wantAbandoned: []string{},
		},
		{
			name:   "every target satisfied under all is complete",
			states: []waitTargetState{targetSatisfied, targetSatisfied},
			join:   joinAll, wantComplete: true,
			wantPending: []string{}, wantResults: []string{"a", "b"}, wantAbandoned: []string{},
		},
		{
			name:   "abandoned is neither pending nor satisfied",
			states: []waitTargetState{targetAbandoned, targetPending},
			join:   joinAny, wantComplete: false,
			wantPending: []string{"b"}, wantResults: []string{}, wantAbandoned: []string{"a"},
			wantFirstErr: "a is gone",
		},
		{
			name:   "abandoned plus satisfied leaves nothing pending",
			states: []waitTargetState{targetAbandoned, targetSatisfied},
			join:   joinAll, wantComplete: false,
			wantPending: []string{}, wantResults: []string{"b"}, wantAbandoned: []string{"a"},
			wantFirstErr: "a is gone",
		},
		{
			name:   "all abandoned can never complete",
			states: []waitTargetState{targetAbandoned, targetAbandoned},
			join:   joinAny, wantComplete: false,
			wantPending: []string{}, wantResults: []string{}, wantAbandoned: []string{"a", "b"},
			wantAllAband: true, wantFirstErr: "a is gone",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			targets := waitStateTargets(tc.states...)
			assert.Equal(t, tc.wantComplete, waitComplete(targets, tc.join))
			assert.Equal(t, tc.wantPending, pendingRefs(targets))
			assert.Equal(t, tc.wantResults, waitResultRefs(collectResults(targets)))
			assert.Equal(t, tc.wantAbandoned, waitAbandonedRefs(collectAbandoned(targets)))
			assert.Equal(t, tc.wantAllAband, allAbandoned(targets))
			if tc.wantFirstErr == "" {
				assert.NoError(t, firstAbandonErr(targets))
			} else {
				require.Error(t, firstAbandonErr(targets))
				assert.Equal(t, tc.wantFirstErr, firstAbandonErr(targets).Error())
			}
		})
	}
}

// TestWaitJoinZeroValueIsAll pins --all as the documented default join: the
// zero value of waitJoin must be joinAll, because runWait only ever sets
// joinAny explicitly.
func TestWaitJoinZeroValueIsAll(t *testing.T) {
	var zero waitJoin
	targets := waitStateTargets(targetSatisfied, targetPending)
	assert.False(t, waitComplete(targets, zero),
		"the zero join must be --all, which is not satisfied by one of two refs")
}

func TestWaitParseModeRejectsUnknown(t *testing.T) {
	_, err := parseWaitMode("banana")
	require.Error(t, err)
	_ = clitest.RequireCLIError(t, err, cli.ExitValidation)

	for _, ok := range []string{"closed", "attention", "needs-human", "stuck"} {
		m, err := parseWaitMode(ok)
		require.NoError(t, err)
		assert.Equal(t, waitMode(ok), m)
	}
}

// waitStep is the state of an issue at one read. The last step repeats.
type waitStep struct {
	status, attention, message string
	missing                    bool // the daemon answers 404
	named                      bool // the miss names the project, as a real daemon does
}

var (
	stepOpen    = waitStep{status: "open"}
	stepClosed  = waitStep{status: "closed"}
	stepMissing = waitStep{missing: true}
)

// newWaitDaemon returns a fake daemon whose issues change state from one read to
// the next. It knows no other issue. reads returns how often the command read an
// issue.
func newWaitDaemon(t *testing.T, issues map[string][]waitStep) (d *clitest.FakeDaemon, reads func(ref string) int) {
	t.Helper()
	d = newBoundFakeDaemon(t)
	reads = func(ref string) int { return len(d.Requests("GET", fakeProjectPath+"/issues/"+ref)) }
	d.Handle("GET "+fakeProjectPath+"/issues/{ref}", func(w http.ResponseWriter, r *http.Request) {
		ref := r.PathValue("ref")
		step := stepMissing
		if steps := issues[ref]; len(steps) > 0 {
			step = steps[min(reads(ref), len(steps))-1]
		}
		if step.missing {
			if !step.named {
				writeError(w, http.StatusNotFound, "issue_not_found", "issue not found")
				return
			}
			clitest.WriteJSON(w, http.StatusNotFound, api.ErrorEnvelope{Status: http.StatusNotFound, Error: api.ErrorBody{
				Code: "issue_not_found", Message: "issue " + ref + " not found in project " + fakeProjectName,
				Hint: "Use project#id to target another project.",
			}})
			return
		}
		issue := fakeIssue(ref, "example work", func(i *api.IssueOut) { i.Status = step.status })
		metadata, err := json.Marshal(map[string]string{cli.AttentionKey: step.attention, cli.AttentionMsgKey: step.message})
		assert.NoError(t, err)
		if step.attention != "" {
			issue.Metadata = db.JSONBlob(metadata)
		}
		clitest.WriteJSON(w, http.StatusOK, fakeShow(issue).Body)
	})
	return d, reads
}

func TestWaitCompletes(t *testing.T) {
	type steps = map[string][]waitStep
	closed := func(ref string) waitResult { return waitResult{Ref: ref, Reason: "closed"} }
	for _, tc := range []struct {
		name         string
		issues       steps
		args         []string
		reads        map[string]int
		human, agent string
		json         waitJSONOutput
	}{
		{
			// The poll interval is too long to pass this test by polling.
			"already closed", steps{"aaa1": {stepClosed}}, []string{"aaa1", "--poll-interval", "10m"},
			map[string]int{"aaa1": 1},
			"aaa1 closed\n", "OK wait aaa1 reason=closed\n", waitJSONOutput{Results: []waitResult{closed("aaa1")}},
		},
		{
			"needs-human", steps{"aaa1": {stepOpen, {status: "open", attention: "stuck"}, {status: "open", attention: "needs-human", message: "blocked on database migration"}}},
			[]string{"aaa1", "--until", "needs-human"},
			map[string]int{"aaa1": 3},
			"aaa1 attention: needs-human — blocked on database migration\n",
			"OK wait aaa1 reason=attention attention=needs-human message=\"blocked on database migration\"\n",
			waitJSONOutput{Results: []waitResult{{Ref: "aaa1", Reason: "attention", Attention: "needs-human", AttentionMsg: "blocked on database migration"}}},
		},
		{
			"attention", steps{"aaa1": {stepOpen, {status: "open", attention: "stuck"}}}, []string{"aaa1", "--until", "attention"},
			map[string]int{"aaa1": 2},
			"aaa1 attention: stuck\n", "OK wait aaa1 reason=attention attention=stuck\n",
			waitJSONOutput{Results: []waitResult{{Ref: "aaa1", Reason: "attention", Attention: "stuck"}}},
		},
		{
			// The issue still open is not reported as pending, which would make the
			// result look incomplete.
			"any returns on the first", steps{"aaa1": {stepOpen, stepClosed}, "bbb2": {stepOpen}}, []string{"aaa1", "bbb2", "--any"},
			map[string]int{"aaa1": 2, "bbb2": 1},
			"aaa1 closed\n", "OK wait aaa1 reason=closed\n", waitJSONOutput{Results: []waitResult{closed("aaa1")}},
		},
		{
			"all waits for every issue", steps{"aaa1": {stepOpen, stepClosed}, "bbb2": {stepOpen, stepOpen, stepClosed}}, []string{"aaa1", "bbb2", "--all"},
			map[string]int{"aaa1": 2, "bbb2": 3},
			"aaa1 closed\nbbb2 closed\n", "OK wait aaa1 reason=closed\nOK wait bbb2 reason=closed\n",
			waitJSONOutput{Results: []waitResult{closed("aaa1"), closed("bbb2")}},
		},
		{
			"any with a bad ref last", steps{"aaa1": {stepClosed}}, []string{"aaa1", "zzzz", "--any", "--poll-interval", "10m"},
			map[string]int{"aaa1": 1, "zzzz": 0},
			"aaa1 closed\n", "OK wait aaa1 reason=closed\n", waitJSONOutput{Results: []waitResult{closed("aaa1")}},
		},
		{
			"any with a bad ref first", steps{"aaa1": {stepClosed}}, []string{"zzzz", "aaa1", "--any", "--poll-interval", "10m"},
			map[string]int{"aaa1": 1, "zzzz": 1},
			"aaa1 closed\n", "OK wait aaa1 reason=closed\n", waitJSONOutput{Results: []waitResult{closed("aaa1")}},
		},
		{
			// ERR means that the command failed, so the deleted issue gets an OK row.
			"any drops a deleted issue", steps{"aaa1": {stepOpen, stepMissing}, "bbb2": {stepOpen, stepOpen, stepClosed}}, []string{"aaa1", "bbb2", "--any"},
			map[string]int{"aaa1": 2, "bbb2": 3},
			"aaa1 error: issue not found\nbbb2 closed\n",
			"OK wait aaa1 reason=abandoned message=\"issue not found\"\nOK wait bbb2 reason=closed\n",
			waitJSONOutput{Results: []waitResult{closed("bbb2")}, Abandoned: []waitAbandoned{{Ref: "aaa1", Reason: "error", Error: "issue not found"}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(mode ...string) string {
				d, reads := newWaitDaemon(t, tc.issues)
				args := append(append(mode, "wait", "--timeout", clitest.WaitSafetyNet, "--poll-interval", "1ms"), tc.args...)
				out := d.Output(args...)
				for ref, want := range tc.reads {
					assert.Equal(t, want, reads(ref), "reads of %s", ref)
				}
				return out
			}
			assert.Equal(t, tc.human, run())
			assert.Equal(t, tc.agent, run("--agent"))
			got := parseWaitJSON(t, run("--json"))
			for i := range got.Results {
				assert.GreaterOrEqual(t, got.Results[i].WaitedMs, int64(0))
				got.Results[i].WaitedMs = 0
			}
			tc.json.Pending = []string{}
			assert.Equal(t, tc.json, got)
		})
	}
}

// A ref that the daemon does not know ends the wait with the daemon's error,
// unless --any can still complete on another ref.
func TestWaitFailsOnMissingIssues(t *testing.T) {
	type steps = map[string][]waitStep
	for _, tc := range []struct {
		name   string
		issues steps
		args   []string
		want   string
		reads  map[string]int
	}{
		{"bad ref", nil, []string{"zzzz"}, "issue not found", map[string]int{"zzzz": 1}},
		{"any, not complete", steps{"aaa1": {stepOpen}}, []string{"aaa1", "zzzz", "--any"}, "zzzz: issue not found", map[string]int{"aaa1": 1, "zzzz": 1}},
		{"all, other ref complete", steps{"aaa1": {stepClosed}}, []string{"aaa1", "zzzz", "--all"}, "zzzz: issue not found", map[string]int{"aaa1": 1, "zzzz": 1}},
		{"all, deleted while waiting", steps{"aaa1": {stepOpen, stepMissing}, "bbb2": {stepOpen}}, []string{"aaa1", "bbb2"}, "issue not found", map[string]int{"aaa1": 2, "bbb2": 1}},
		{"any, every issue deleted", steps{"aaa1": {stepOpen, stepMissing}, "bbb2": {stepOpen, stepMissing}}, []string{"aaa1", "bbb2", "--any"}, "issue not found", map[string]int{"aaa1": 2, "bbb2": 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, reads := newWaitDaemon(t, tc.issues)
			_, _, err := d.Run(append([]string{"wait", "--timeout", clitest.WaitSafetyNet, "--poll-interval", "1ms"}, tc.args...)...)
			cliErr := clitest.RequireCLIError(t, err, cli.ExitNotFound)
			assert.Equal(t, tc.want, cliErr.Message)
			for ref, want := range tc.reads {
				assert.Equal(t, want, reads(ref), "reads of %s", ref)
			}
		})
	}
}

func TestWaitCanceledDuringPollSleep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(time.Second, cancel)
		run := waitRun{poll: 5 * time.Second, deadline: time.Now().Add(10 * time.Second)}
		err := waitPollLoop(ctx, http.DefaultClient, "http://daemon.example", run, waitStateTargets(targetPending), &waitReporter{})
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 130, cli.ExitCodeForErr(err, true))

		var stderr bytes.Buffer
		cli.EmitAgentError(&stderr, "wait", err)
		assert.Equal(t, "ERR wait canceled: interrupted by caller\n", stderr.String())
		stderr.Reset()
		cli.EmitJSONError(&stderr, err, true)
		assert.JSONEq(t, `{"error":{"kind":"canceled","code":"canceled","message":"interrupted by caller","exit_code":130}}`, stderr.String())
	})
}

func TestWaitCanceledBeforeDeadlineResumesAfterDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := waitRun{poll: 5 * time.Second, deadline: time.Now().Add(time.Second)}
		ctx, cancel := context.WithDeadline(t.Context(), run.deadline)
		cancel()
		time.Sleep(2 * time.Second)
		err := waitPollLoop(ctx, http.DefaultClient, "http://daemon.example", run, waitStateTargets(targetPending), &waitReporter{})
		require.ErrorIs(t, err, context.Canceled)
		_ = clitest.RequireCLIError(t, err, 130)
	})
}

func TestWaitTimeoutReportsPendingAndExitCode(t *testing.T) {
	d, _ := newWaitDaemon(t, map[string][]waitStep{"aaa1": {stepOpen}, "bbb2": {stepOpen}})
	args := []string{"wait", "aaa1", "bbb2", "--poll-interval", "1ms", "--timeout", "50ms"}

	stdout, stderr, err := clitest.ExecuteRootCapture(t, d.Context(), args...)
	_ = clitest.RequireCLIError(t, err, ExitWaitTimeout)
	assert.Empty(t, stdout)
	assert.Equal(t, "kata: wait timed out after 50ms; pending: aaa1, bbb2\n", stderr)

	stdout, _, err = clitest.ExecuteRootCapture(t, d.Context(), append(args, "--json")...)
	_ = clitest.RequireCLIError(t, err, ExitWaitTimeout)
	assert.Equal(t, waitJSONOutput{Results: []waitResult{}, TimedOut: true, Pending: []string{"aaa1", "bbb2"}}, parseWaitJSON(t, stdout))
}

func TestWaitRejectsInvalidFlags(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
		exit int
	}{
		{[]string{"--any", "--all"}, "--any and --all are mutually exclusive", cli.ExitUsage},
		{[]string{"--poll-interval", "0s"}, "--poll-interval must be greater than 0", cli.ExitValidation},
		// Without this check, a negative timeout would wait forever, like 0.
		{[]string{"--timeout", "-1s"}, "--timeout must not be negative (0 = wait forever)", cli.ExitValidation},
	} {
		_, _, err := clitest.NewFakeDaemon(t).Run(append([]string{"wait", "aaa1"}, tc.args...)...)
		assert.Equal(t, tc.want, clitest.RequireCLIError(t, err, tc.exit).Message)
	}
	// Agents often forget the unit, so the error must name the spelling to use.
	_, _, err := clitest.NewFakeDaemon(t).Run("wait", "aaa1", "--timeout", "1800")
	assert.ErrorContains(t, err, `"1800s"`)
}

// TestWaitTimeoutBoundsHungFetch: a daemon state fetch that never returns must
// be bounded by --timeout. Ref resolution answers immediately, but the issue
// GET hangs; the command must still return an ExitWaitTimeout well before the
// server's hard cap rather than blocking on the stuck request.
func TestWaitTimeoutBoundsHungFetch(t *testing.T) {
	var canceled atomic.Bool
	srv := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/projects/resolve":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"kata"}}`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/projects/1/issues/"):
			// Hang until the client cancels (its deadline) or a hard cap that
			// only trips if the fetch was never bounded.
			select {
			case <-r.Context().Done():
				canceled.Store(true)
			case <-time.After(5 * time.Second):
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	clitest.ResetFlags(t)
	ctx, cancel := context.WithTimeout(clitest.ContextWithBaseURL(t.Context(), srv.URL), 2*time.Second)
	defer cancel()
	_, _, err := clitest.ExecuteRootCapture(t, ctx,
		"wait", "kata#abcd", "--timeout", "300ms", "--poll-interval", "50ms")

	_ = clitest.RequireCLIError(t, err, ExitWaitTimeout)
	require.NoError(t, ctx.Err(),
		"a hung daemon fetch must be bounded by --timeout, not block on the stuck request")
	srv.Close()
	assert.True(t, canceled.Load(), "the hung daemon fetch must be canceled when --timeout expires")
}

// TestWaitTimeoutBoundsRefResolution: --timeout is the whole command's
// wall-clock budget, not only the post-resolution poll loop. If project/ref
// resolution stalls, the command must return ExitWaitTimeout promptly instead
// of waiting for the default per-request HTTP timeout.
func TestWaitTimeoutBoundsRefResolution(t *testing.T) {
	var canceled atomic.Bool
	srv := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/resolve":
			// The server notices a client disconnect only after the body is read.
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
				canceled.Store(true)
			case <-time.After(5 * time.Second):
				_, _ = w.Write([]byte(`{"project":{"id":1,"name":"kata"}}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	clitest.ResetFlags(t)
	ctx, cancel := context.WithTimeout(clitest.ContextWithBaseURL(t.Context(), srv.URL), 2*time.Second)
	defer cancel()
	_, _, err := clitest.ExecuteRootCapture(t, ctx,
		"wait", "kata#abcd", "--timeout", "300ms", "--poll-interval", "50ms")

	_ = clitest.RequireCLIError(t, err, ExitWaitTimeout)
	require.NoError(t, ctx.Err(),
		"a stalled ref resolution must be bounded by --timeout, not the default HTTP timeout")
	srv.Close()
	assert.True(t, canceled.Load(), "the stalled ref resolution must be canceled when --timeout expires")
}

// The interrupted request must not count toward the consecutive-failure budget.
func TestWaitInterruptedRequest(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interruptAt int // 0 for project resolution, otherwise the issue GET number
		timeout     bool
	}{
		{"cancel resolution", 0, false},
		{"cancel first fetch", 1, false},
		{"cancel after two transient failures", 3, false},
		{"timeout after two transient failures", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var gets atomic.Int32
			srv := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/projects/resolve":
					if tc.interruptAt != 0 {
						_, _ = io.WriteString(w, `{"project":{"id":1,"name":"kata"}}`)
						return
					}
					_, _ = io.Copy(io.Discard, r.Body)
				case "/api/v1/projects/1/issues/abcd":
					if int(gets.Add(1)) < tc.interruptAt {
						http.Error(w, "transient", http.StatusInternalServerError)
						return
					}
				default:
					http.NotFound(w, r)
					return
				}
				if !tc.timeout {
					cancel()
				}
				select {
				case <-r.Context().Done():
				case <-time.After(5 * time.Second):
				}
			}))
			t.Cleanup(srv.Close)
			stdout, stderr, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(ctx, srv.URL),
				"wait", "kata#abcd", "--timeout", "500ms", "--poll-interval", "20ms", "--agent")
			if tc.timeout {
				_ = clitest.RequireCLIError(t, err, ExitWaitTimeout)
				return
			}
			assert.Empty(t, stdout)
			assert.Equal(t, "ERR wait canceled: interrupted by caller\n", stderr)
			require.ErrorIs(t, err, context.Canceled)
			_ = clitest.RequireCLIError(t, err, 130)
		})
	}
}

// TestWaitParentDeadlineDuringResolutionIsNotWaitTimeout: when the command runs
// under a parent context whose deadline fires before --timeout (e.g. a caller
// using ExecuteContext with its own budget), a ref resolution cut short by that
// parent deadline must surface as the resolution error, not be misclassified as
// ExitWaitTimeout with timed_out=true — the wait command's own timeout budget
// was never exhausted.
func TestWaitParentDeadlineDuringResolutionIsNotWaitTimeout(t *testing.T) {
	srv := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/resolve":
			// The server notices a client disconnect only after the body is read.
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				_, _ = w.Write([]byte(`{"project":{"id":1,"name":"kata"}}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	clitest.ResetFlags(t)
	parentCtx, cancel := context.WithTimeout( //nolint:kennlint // deadlinetest: the parent deadline is the expected result; the fake holds resolution until the client disconnects
		clitest.ContextWithBaseURL(t.Context(), srv.URL), 200*time.Millisecond)
	defer cancel()
	_, _, err := clitest.ExecuteRootCapture(t, parentCtx,
		"wait", "kata#abcd", "--timeout", "5s", "--poll-interval", "50ms")

	require.Error(t, err)
	if ce, ok := errors.AsType[*cli.Error](err); ok {
		assert.NotEqual(t, ExitWaitTimeout, ce.ExitCode,
			"a parent-context deadline during resolution must not be reported as the wait's own --timeout")
	}
}

// TestWaitAnyInitialPassStopsAfterJoinMet: in --any the initial pass must stop
// fetching once a ref already satisfies the join. Otherwise a later stalled
// fetch (with no --timeout to bound it) hangs even though the wait is already
// met.
func TestWaitAnyInitialPassStopsAfterJoinMet(t *testing.T) {
	var laterFetches atomic.Int32
	srv := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/projects/resolve":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"kata"}}`))
		case strings.HasSuffix(r.URL.Path, "/issues/aaaa"):
			_, _ = w.Write([]byte(`{"issue":{"short_id":"aaaa","status":"closed","metadata":{},"revision":1}}`))
		case strings.HasSuffix(r.URL.Path, "/issues/bbbb"):
			laterFetches.Add(1)
			_, _ = w.Write([]byte(`{"issue":{"short_id":"bbbb","status":"open","metadata":{},"revision":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	clitest.ResetFlags(t)
	stdout, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), srv.URL),
		"wait", "kata#aaaa", "kata#bbbb", "--any", "--poll-interval", "50ms")

	require.NoError(t, err)
	assert.Contains(t, stdout, "aaaa")
	assert.Zero(t, laterFetches.Load(),
		"--any must stop fetching once the initial pass satisfies the join")
}

func TestWaitBatchIdentifiesBadRefs(t *testing.T) {
	unknown := []waitStep{{missing: true, named: true}}
	d, _ := newWaitDaemon(t, map[string][]waitStep{
		"aaa1": {stepOpen}, "bbb2": {stepOpen}, "zzzz": unknown, "zzzy": unknown, "y2ta": unknown,
	})
	run := func(missing string, extra ...string) string {
		t.Helper()
		_, stderr, err := clitest.ExecuteRootCapture(t, d.Context(), append([]string{"wait", "aaa1", missing, "bbb2", "--all"}, extra...)...)
		_ = clitest.RequireCLIError(t, err, cli.ExitNotFound)
		return stderr
	}

	assert.Contains(t, run("zzzz"), "kata: issue zzzz not found in project example-project")
	assert.Contains(t, run("zzzz", "--agent"), "ERR wait not_found: issue zzzz not found in project example-project")
	assert.JSONEq(t, `{"error":{"kind":"not_found","code":"issue_not_found","message":"issue zzzz not found in project example-project","hint":"Use project#id to target another project.","exit_code":4}}`, run("zzzz", "--json"))
	assert.Equal(t, "ERR wait not_found: issue \"kata\\n#zzzz\" not found in project example-project\nHint: Use project#id to target another project.\n", run("kata\n#zzzz", "--agent"))
	assert.Equal(t, "kata: cannot resolve refs: issue y2ta not found in project example-project, issue zzzy not found in project example-project\nhint: Use project#id to target another project.\n", run("y2ta", "zzzy"))
	assert.Equal(t, "ERR wait not_found: cannot resolve refs: issue \"kata\\n#zzzz\" not found in project example-project, issue zzzy not found in project example-project\nHint: Use project#id to target another project.\n", run("kata\n#zzzz", "zzzy", "--agent"))
	assert.JSONEq(t, `{"error":{"kind":"not_found","code":"issue_not_found","message":"issue kata\r#zzzz not found in project example-project","hint":"Use project#id to target another project.","exit_code":4}}`,
		run("kata\r#zzzz", "--json"))
	assert.JSONEq(t, `{"error":{"kind":"not_found","message":"cannot resolve refs: issue kata\r#zzzz not found in project example-project, issue zzzy not found in project example-project","hint":"Use project#id to target another project.","exit_code":4}}`,
		run("kata\r#zzzz", "zzzy", "--json"))
}

// --- test-local HTTP seeding helpers (goroutine-safe: no *testing.T) ----

// parseWaitJSON decodes the --json wait payload from stdout.
func parseWaitJSON(t *testing.T, stdout string) waitJSONOutput {
	t.Helper()
	var obj waitJSONOutput
	require.NoErrorf(t, json.Unmarshal([]byte(strings.TrimSpace(stdout)), &obj),
		"wait --json output must be parseable; got %q", stdout)
	return obj
}

func TestWaitRecheckReopenedStaysPending(t *testing.T) {
	t.Run("reopened stays pending", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			targets := waitStateTargets(targetSatisfied, targetPending)
			for _, target := range targets {
				target.refForAPI = target.arg
			}
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				status := "closed"
				if strings.HasSuffix(req.URL.Path, "/a") {
					status = "open"
				}
				body := fmt.Sprintf(`{"issue":{"status":%q}}`, status)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			run := waitRun{mode: waitClosed, recheck: true, poll: time.Second, deadline: time.Now().Add(2 * time.Second)}
			require.NoError(t, waitPollLoop(t.Context(), client, "http://daemon.example", run, targets, &waitReporter{hold: true}))
			assert.Equal(t, []string{"a"}, pendingRefs(targets))
			assert.Equal(t, []string{"b"}, waitResultRefs(collectResults(targets)))
		})
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
