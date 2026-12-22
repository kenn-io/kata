package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/testenv"
)

func TestWaitClassifyFetchErr(t *testing.T) {
	cases := []struct {
		name          string
		err           error
		wantPermanent bool
	}{
		{
			name:          "not-found-4xx-is-permanent",
			err:           apiErrFromBody(http.StatusNotFound, []byte(`{"error":{"code":"issue_not_found","message":"issue not found"}}`)),
			wantPermanent: true,
		},
		{
			name:          "bad-request-4xx-is-permanent",
			err:           apiErrFromBody(http.StatusBadRequest, []byte(`{"error":{"code":"validation","message":"bad ref"}}`)),
			wantPermanent: true,
		},
		{
			name:          "server-5xx-is-transient",
			err:           apiErrFromBody(http.StatusInternalServerError, []byte(`{"error":{"code":"internal","message":"boom"}}`)),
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
	_ = requireCLIError(t, err, ExitValidation)

	for _, ok := range []string{"closed", "attention", "needs-human", "stuck"} {
		m, err := parseWaitMode(ok)
		require.NoError(t, err)
		assert.Equal(t, waitMode(ok), m)
	}
}

// --- integration tests --------------------------------------------------

const (
	waitFastPoll  = "25ms"
	waitSafetyNet = "5s"
	waitMutDelay  = 120 * time.Millisecond
)

func TestWaitAlreadyClosedReturnsImmediately(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "finished work")
	require.NoError(t, closeIssueHTTP(t.Context(), env, pid, ref))

	stdout, _, err := runCLIWithErr(t, env, dir,
		"wait", ref, "--poll-interval", "10m", "--timeout", "1s")
	require.NoError(t, err, "already-closed should not enter the poll loop")
	assert.Contains(t, stdout, ref)
	assert.Contains(t, stdout, "closed")
}

func TestWaitClosesAfterDelay(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "will close soon")

	errc := make(chan error, 1)
	go func() {
		time.Sleep(waitMutDelay)
		errc <- closeIssueHTTP(t.Context(), env, pid, ref)
	}()

	stdout, _, err := runCLIWithErr(t, env, dir,
		"wait", ref, "--poll-interval", waitFastPoll, "--timeout", waitSafetyNet)
	require.NoError(t, <-errc)
	require.NoError(t, err)
	assert.Contains(t, stdout, ref)
	assert.Contains(t, stdout, "closed")
}

func TestWaitUntilNeedsHumanSurfacesMessage(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "needs a human")

	errc := make(chan error, 1)
	go func() {
		time.Sleep(waitMutDelay)
		errc <- setAttentionHTTP(t.Context(), env, pid, ref, "needs-human", "blocked on database migration")
	}()

	stdout, _, err := runCLIWithErr(t, env, dir,
		"wait", ref, "--until", "needs-human", "--poll-interval", waitFastPoll, "--timeout", waitSafetyNet)
	require.NoError(t, <-errc)
	require.NoError(t, err)
	assert.Contains(t, stdout, "needs-human")
	assert.Contains(t, stdout, "blocked on database migration")
}

func TestWaitUntilAttentionFiresOnStuck(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "stuck work")

	errc := make(chan error, 1)
	go func() {
		time.Sleep(waitMutDelay)
		errc <- setAttentionHTTP(t.Context(), env, pid, ref, "stuck", "")
	}()

	stdout, _, err := runCLIWithErr(t, env, dir,
		"wait", ref, "--until", "attention", "--poll-interval", waitFastPoll, "--timeout", waitSafetyNet)
	require.NoError(t, <-errc)
	require.NoError(t, err)
	assert.Contains(t, stdout, "stuck")
}

func TestWaitUntilAttentionFiresOnNovelLevel(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "novel level")

	errc := make(chan error, 1)
	go func() {
		time.Sleep(waitMutDelay)
		_, err := env.DB.ExecContext(t.Context(), `UPDATE issues SET metadata='{"work.attention":"on-fire"}' WHERE short_id=?`, ref)
		errc <- err
	}()

	stdout, _, err := runCLIWithErr(t, env, dir,
		"wait", ref, "--until", "attention", "--poll-interval", waitFastPoll, "--timeout", waitSafetyNet)
	require.NoError(t, <-errc)
	require.NoError(t, err)
	assert.Contains(t, stdout, "on-fire")
}

func TestWaitAttentionModeCompletesOnClose(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "closes instead of flagging")

	errc := make(chan error, 1)
	go func() {
		time.Sleep(waitMutDelay)
		errc <- closeIssueHTTP(t.Context(), env, pid, ref)
	}()

	stdout, _, err := runCLIWithErr(t, env, dir,
		"wait", ref, "--until", "needs-human", "--poll-interval", waitFastPoll, "--timeout", waitSafetyNet)
	require.NoError(t, <-errc)
	require.NoError(t, err)
	assert.Contains(t, stdout, "closed")
}

func TestWaitAnyReturnsOnFirst(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref1 := createIssue(t, env, pid, "first ref")
	ref2 := createIssue(t, env, pid, "second ref never closes")

	errc := make(chan error, 1)
	go func() {
		time.Sleep(waitMutDelay)
		errc <- closeIssueHTTP(t.Context(), env, pid, ref1)
	}()

	// --timeout is a safety net; if --any did not short-circuit, ref2 never
	// closes and the command would time out (nonzero exit) instead.
	stdout, _, err := runCLIWithErr(t, env, dir,
		"wait", ref1, ref2, "--any", "--poll-interval", waitFastPoll, "--timeout", waitSafetyNet)
	require.NoError(t, <-errc)
	require.NoError(t, err)
	assert.Contains(t, stdout, ref1)
}

func TestWaitAllWaitsForEvery(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref1 := createIssue(t, env, pid, "first of two")
	ref2 := createIssue(t, env, pid, "second of two")

	errc := make(chan error, 1)
	go func() {
		e1 := (error)(nil)
		time.Sleep(waitMutDelay)
		e1 = closeIssueHTTP(t.Context(), env, pid, ref1)
		time.Sleep(waitMutDelay)
		e2 := closeIssueHTTP(t.Context(), env, pid, ref2)
		errc <- errors.Join(e1, e2)
	}()

	stdout, _, err := runCLIWithErr(t, env, dir,
		"wait", ref1, ref2, "--all", "--poll-interval", waitFastPoll, "--timeout", waitSafetyNet)
	require.NoError(t, <-errc)
	require.NoError(t, err)
	assert.Contains(t, stdout, ref1)
	assert.Contains(t, stdout, ref2)
}

func TestWaitCanceledDuringPollSleep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(time.Second, cancel)
		run := waitRun{poll: 5 * time.Second, deadline: time.Now().Add(10 * time.Second)}
		err := waitPollLoop(ctx, http.DefaultClient, "http://daemon.example", run, waitStateTargets(targetPending), &waitReporter{})
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 130, exitCodeForErr(err, true))

		var stderr bytes.Buffer
		emitAgentError(&stderr, "wait", err)
		assert.Equal(t, "ERR wait canceled: interrupted by caller\n", stderr.String())
		stderr.Reset()
		emitJSONError(&stderr, err, true)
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
		_ = requireCLIError(t, err, 130)
	})
}

func TestWaitTimeoutReportsPendingAndExitCode(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "never changes")

	_, stderr, err := runCLIWithErr(t, env, dir,
		"wait", ref, "--poll-interval", waitFastPoll, "--timeout", "200ms")
	_ = requireCLIError(t, err, ExitWaitTimeout)
	assert.Contains(t, stderr, "pending")
	assert.Contains(t, stderr, ref)
}

func TestWaitTimeoutJSONEmitsObject(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "never changes json")

	stdout, _, err := runCLIWithErr(t, env, dir,
		"--json", "wait", ref, "--poll-interval", waitFastPoll, "--timeout", "200ms")
	_ = requireCLIError(t, err, ExitWaitTimeout)

	obj := parseWaitJSON(t, stdout)
	assert.True(t, obj.TimedOut)
	assert.Contains(t, obj.Pending, ref)
	assert.Empty(t, obj.Results)
}

func TestWaitUsageAnyAllConflict(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "conflict")

	_, err := runCLICapture(t, env, dir, "wait", ref, "--any", "--all")
	_ = requireCLIError(t, err, ExitUsage)
}

func TestWaitUsageZeroPollInterval(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "bad poll")

	_, err := runCLICapture(t, env, dir, "wait", ref, "--poll-interval", "0s")
	_ = requireCLIError(t, err, ExitValidation)
}

// TestWaitUsageNegativeTimeout: a negative --timeout must be rejected, not
// silently treated like 0 (wait forever) because the poll loop only arms a
// deadline when timeout > 0. A typo like --timeout=-1s must fail fast.
func TestWaitUsageNegativeTimeout(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "bad timeout")

	_, err := runCLICapture(t, env, dir, "wait", ref, "--timeout", "-1s")
	_ = requireCLIError(t, err, ExitValidation)
}

// TestWaitUsageBareTimeoutSuggestsUnit: "--timeout 1800" (no unit) is the
// first mistake real agents make (kenn-io/kata#159). It must fail at flag
// parsing with an error suggesting the "1800s" spelling, not Go's stock
// parse failure.
func TestWaitUsageBareTimeoutSuggestsUnit(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "bare timeout")

	_, err := runCLICapture(t, env, dir, "wait", ref, "--timeout", "1800")
	if err == nil {
		t.Fatal("bare --timeout 1800: want error, got nil")
	}
	if !strings.Contains(err.Error(), `"1800s"`) {
		t.Fatalf("bare --timeout error %q does not suggest \"1800s\"", err)
	}
}

// TestWaitTimeoutBoundsHungFetch: a daemon state fetch that never returns must
// be bounded by --timeout. Ref resolution answers immediately, but the issue
// GET hangs; the command must still return an ExitWaitTimeout well before the
// server's hard cap rather than blocking on the stuck request.
func TestWaitTimeoutBoundsHungFetch(t *testing.T) {
	var canceled atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

	resetFlags(t)
	ctx, cancel := context.WithTimeout(contextWithBaseURL(t.Context(), srv.URL), 2*time.Second)
	defer cancel()
	_, _, err := executeRootCapture(t, ctx,
		"wait", "kata#abcd", "--timeout", "300ms", "--poll-interval", "50ms")

	_ = requireCLIError(t, err, ExitWaitTimeout)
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

	resetFlags(t)
	ctx, cancel := context.WithTimeout(contextWithBaseURL(t.Context(), srv.URL), 2*time.Second)
	defer cancel()
	_, _, err := executeRootCapture(t, ctx,
		"wait", "kata#abcd", "--timeout", "300ms", "--poll-interval", "50ms")

	_ = requireCLIError(t, err, ExitWaitTimeout)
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
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			stdout, stderr, err := executeRootCapture(t, contextWithBaseURL(ctx, srv.URL),
				"wait", "kata#abcd", "--timeout", "500ms", "--poll-interval", "20ms", "--agent")
			if tc.timeout {
				_ = requireCLIError(t, err, ExitWaitTimeout)
				return
			}
			assert.Empty(t, stdout)
			assert.Equal(t, "ERR wait canceled: interrupted by caller\n", stderr)
			require.ErrorIs(t, err, context.Canceled)
			_ = requireCLIError(t, err, 130)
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

	resetFlags(t)
	parentCtx, cancel := context.WithTimeout( //nolint:kennlint // deadlinetest: the parent deadline is the expected result; the fake holds resolution until the client disconnects
		contextWithBaseURL(t.Context(), srv.URL), 200*time.Millisecond)
	defer cancel()
	_, _, err := executeRootCapture(t, parentCtx,
		"wait", "kata#abcd", "--timeout", "5s", "--poll-interval", "50ms")

	require.Error(t, err)
	if ce, ok := errors.AsType[*cliError](err); ok {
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

	resetFlags(t)
	stdout, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), srv.URL),
		"wait", "kata#aaaa", "kata#bbbb", "--any", "--poll-interval", "50ms")

	require.NoError(t, err)
	assert.Contains(t, stdout, "aaaa")
	assert.Zero(t, laterFetches.Load(),
		"--any must stop fetching once the initial pass satisfies the join")
}

func TestWaitBadRefFailsFast(t *testing.T) {
	env, dir, _ := setupCLIWorkspace(t)

	_, err := runCLICapture(t, env, dir,
		"wait", "zzzz", "--poll-interval", "10m", "--timeout", "1s")
	require.Error(t, err)
	_ = requireCLIError(t, err, ExitNotFound)
}

func TestWaitBatchIdentifiesBadRefs(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	first := createIssue(t, env, pid, "Pack crates")
	last := createIssue(t, env, pid, "Print labels")
	run := func(missing string, extra ...string) string {
		t.Helper()
		args := []string{"--workspace", dir, "wait", first, missing, last, "--all", "--timeout", "1s"}
		_, stderr, err := executeRootCapture(t, contextWithBaseURL(t.Context(), env.URL), append(args, extra...)...)
		_ = requireCLIError(t, err, ExitNotFound)
		return stderr
	}

	assert.Contains(t, run("zzzz"), "kata: zzzz: issue not found")
	assert.Contains(t, run("zzzz", "--agent"), "ERR wait not_found: zzzz: issue not found")
	assert.JSONEq(t, `{"error":{"kind":"not_found","code":"issue_not_found","message":"zzzz: issue not found","exit_code":4}}`, run("zzzz", "--json"))
	assert.Equal(t, "ERR wait not_found: \"kata\\n#zzzz\": issue not found\n", run("kata\n#zzzz", "--agent"))
	assert.Equal(t, "ERR wait not_found: cannot resolve refs: \"kata\\n#zzzz\", zzzy\n", run("kata\n#zzzz", "zzzy", "--agent"))
	assert.JSONEq(t, `{"error":{"kind":"not_found","code":"issue_not_found","message":"kata\r#zzzz: issue not found","exit_code":4}}`,
		run("kata\r#zzzz", "--json"))
	assert.JSONEq(t, `{"error":{"kind":"not_found","message":"cannot resolve refs: kata\r#zzzz, zzzy","exit_code":4}}`,
		run("kata\r#zzzz", "zzzy", "--json"))
}

func TestWaitAnySucceedsWhenOtherRefAlreadySatisfiedBadRefLast(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "already closed, bad ref last")
	require.NoError(t, closeIssueHTTP(t.Context(), env, pid, ref))

	stdout, _, err := runCLIWithErr(t, env, dir,
		"wait", ref, "zzzz", "--any", "--poll-interval", "10m", "--timeout", "1s")
	require.NoError(t, err, "already-satisfied --any join should not enter the poll loop")
	assert.Contains(t, stdout, ref)
	assert.Contains(t, stdout, "closed")
}

func TestWaitAnySucceedsWhenOtherRefAlreadySatisfiedBadRefFirst(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "already closed, bad ref first")
	require.NoError(t, closeIssueHTTP(t.Context(), env, pid, ref))

	stdout, _, err := runCLIWithErr(t, env, dir,
		"wait", "zzzz", ref, "--any", "--poll-interval", "10m", "--timeout", "1s")
	require.NoError(t, err, "already-satisfied --any join should not enter the poll loop")
	assert.Contains(t, stdout, ref)
	assert.Contains(t, stdout, "closed")
}

func TestWaitAnyStillFailsFastOnBadRefWhenJoinUnsatisfied(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "still open, never closes")

	_, err := runCLICapture(t, env, dir,
		"wait", ref, "zzzz", "--any", "--poll-interval", "10m", "--timeout", "1s")
	require.Error(t, err)
	_ = requireCLIError(t, err, ExitNotFound)
}

func TestWaitAllStillFailsOnBadRefEvenWhenOtherRefAlreadySatisfied(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "already closed, but --all with bad ref")
	require.NoError(t, closeIssueHTTP(t.Context(), env, pid, ref))

	_, err := runCLICapture(t, env, dir,
		"wait", ref, "zzzz", "--all", "--poll-interval", waitFastPoll, "--timeout", waitSafetyNet)
	require.Error(t, err)
	_ = requireCLIError(t, err, ExitNotFound)
}

func waitReadProxy(t *testing.T, env *testenv.Env, afterRead func(*http.Response) error) string {
	t.Helper()
	backend, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(backend) },
		ModifyResponse: func(resp *http.Response) error {
			if resp.Request.Method == http.MethodGet {
				assert.NoError(t, afterRead(resp), "mutate issue after wait read")
			}
			return nil
		},
	}
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	return srv.URL
}

// deleteAfterWaitRead forwards to the real daemon, deleting ref only after
// its first successful GET has captured the open issue. Once the wait observes
// the 404, it closes closeRef, if supplied. This orders mutations by reads rather
// than assuming the CLI starts and polls within waitMutDelay.
func deleteAfterWaitRead(t *testing.T, env *testenv.Env, pid int64, ref, closeRef string) string {
	t.Helper()
	return waitReadProxy(t, env, func(resp *http.Response) error {
		if resp.Request.URL.Path !=
			fmt.Sprintf("/api/v1/projects/%d/issues/%s", pid, ref) {
			return nil
		}
		var err error
		switch resp.StatusCode {
		case http.StatusOK:
			err = deleteIssueHTTP(resp.Request.Context(), env, pid, ref)
		case http.StatusNotFound:
			if closeRef != "" {
				err = closeIssueHTTP(resp.Request.Context(), env, pid, closeRef)
			}
		}
		return err
	})
}

// TestWaitAllAbortsOnDeletedRefMidWait: a ref deleted while --all is polling
// is a permanent 404, so the wait aborts promptly with the daemon's not-found
// exit code (4) rather than treating it as a transient blip and eventually
// failing with a generic internal error.
func TestWaitAllAbortsOnDeletedRefMidWait(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "deleted mid-wait")

	waitURL := deleteAfterWaitRead(t, env, pid, ref, "")

	ctx, cancel := context.WithTimeout(contextWithBaseURL(t.Context(), waitURL), 3*time.Second)
	defer cancel()
	_, _, err := executeRootCapture(t, ctx, "--workspace", dir,
		"wait", ref, "--poll-interval", waitFastPoll, "--timeout", waitSafetyNet)
	_ = requireCLIError(t, err, ExitNotFound)
	require.NoError(t, ctx.Err(),
		"a permanent 404 should abort promptly, not burn the whole timeout")
}

// TestWaitAnyAbandonsDeletedRefCompletesOnOther: in --any mode a ref that is
// deleted mid-wait is abandoned (reported, no longer polled) while the wait
// keeps running and completes on the second ref that closes later.
func TestWaitAnyAbandonsDeletedRefCompletesOnOther(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref1 := createIssue(t, env, pid, "abandoned ref")
	ref2 := createIssue(t, env, pid, "closes later")

	waitURL := deleteAfterWaitRead(t, env, pid, ref1, ref2)

	stdout, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), waitURL), "--workspace", dir,
		"wait", ref1, ref2, "--any", "--poll-interval", waitFastPoll, "--timeout", waitSafetyNet)
	require.NoError(t, err)
	assert.Contains(t, stdout, ref2)
	assert.Contains(t, stdout, "closed")
	// The abandoned ref is surfaced on its own line noting the error.
	assert.Contains(t, stdout, ref1)
	assert.Contains(t, stdout, "error")
}

// TestWaitAnyAbandonedAgentUsesNonErrorRow: in --agent --any mode a ref
// abandoned mid-wait must not emit an ERR line (the agent contract reserves
// ERR for command failure) when the overall command later succeeds on another
// ref. The abandoned ref is surfaced as a non-error row instead.
func TestWaitAnyAbandonedAgentUsesNonErrorRow(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref1 := createIssue(t, env, pid, "abandoned agent ref")
	ref2 := createIssue(t, env, pid, "closes later agent")

	waitURL := deleteAfterWaitRead(t, env, pid, ref1, ref2)

	stdout, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), waitURL), "--workspace", dir,
		"--agent", "wait", ref1, ref2, "--any", "--poll-interval", waitFastPoll, "--timeout", waitSafetyNet)
	require.NoError(t, err)

	// Command succeeded, so no streamed line may carry the ERR failure prefix.
	assert.NotContains(t, stdout, "ERR ")
	// The completed ref is a normal OK completion row.
	assert.Contains(t, stdout, "reason=closed")
	assert.Contains(t, stdout, ref2)
	// The abandoned ref is surfaced as a non-error row keyed by reason.
	assert.Contains(t, stdout, "reason=abandoned")
	assert.Contains(t, stdout, ref1)
}

// TestWaitAnyAbandonedRefAppearsInJSON: the --json payload carries an
// abandoned ref in its own per-ref list (not in results or pending).
func TestWaitAnyAbandonedRefAppearsInJSON(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref1 := createIssue(t, env, pid, "abandoned json ref")
	ref2 := createIssue(t, env, pid, "closes later json")

	waitURL := deleteAfterWaitRead(t, env, pid, ref1, ref2)

	stdout, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), waitURL), "--workspace", dir,
		"--json", "wait", ref1, ref2, "--any", "--poll-interval", waitFastPoll, "--timeout", waitSafetyNet)
	require.NoError(t, err)

	obj := parseWaitJSON(t, stdout)
	assert.False(t, obj.TimedOut)
	assert.NotContains(t, obj.Pending, ref1, "abandoned ref must not be reported as pending")
	require.Len(t, obj.Results, 1)
	assert.Equal(t, ref2, obj.Results[0].Ref)
	require.Len(t, obj.Abandoned, 1)
	assert.Equal(t, ref1, obj.Abandoned[0].Ref)
	assert.Equal(t, "error", obj.Abandoned[0].Reason)
}

// TestWaitAnyJSONSuccessLeavesPendingEmpty: a successful --any --json wait
// must not report the un-needed second ref in `pending`. `pending` is
// documented as timeout-only (refs still unmet when the wait times out); on a
// successful join it must be empty so the result does not look incomplete.
func TestWaitAnyJSONSuccessLeavesPendingEmpty(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref1 := createIssue(t, env, pid, "closes first json any")
	ref2 := createIssue(t, env, pid, "never satisfied json any")

	errc := make(chan error, 1)
	go func() {
		time.Sleep(waitMutDelay)
		errc <- closeIssueHTTP(t.Context(), env, pid, ref1)
	}()

	stdout, _, err := runCLIWithErr(t, env, dir,
		"--json", "wait", ref1, ref2, "--any", "--poll-interval", waitFastPoll, "--timeout", waitSafetyNet)
	require.NoError(t, <-errc)
	require.NoError(t, err)

	obj := parseWaitJSON(t, stdout)
	assert.False(t, obj.TimedOut)
	require.Len(t, obj.Results, 1)
	assert.Equal(t, ref1, obj.Results[0].Ref)
	assert.Empty(t, obj.Pending,
		"a successful --any wait must not list the un-needed ref as pending")
}

// TestWaitAnyAllRefsDeletedReturnsFirstError: when every ref is deleted
// mid-wait in --any mode, the wait returns the first permanent error rather
// than spinning forever.
func TestWaitAnyAllRefsDeletedReturnsFirstError(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref1 := createIssue(t, env, pid, "both deleted 1")
	ref2 := createIssue(t, env, pid, "both deleted 2")

	errc := make(chan error, 2)
	go func() {
		time.Sleep(waitMutDelay)
		errc <- deleteIssueHTTP(t.Context(), env, pid, ref1)
		errc <- deleteIssueHTTP(t.Context(), env, pid, ref2)
	}()

	_, err := runCLICapture(t, env, dir,
		"wait", ref1, ref2, "--any", "--poll-interval", waitFastPoll, "--timeout", waitSafetyNet)
	require.NoError(t, <-errc)
	require.NoError(t, <-errc)
	_ = requireCLIError(t, err, ExitNotFound)
}

func TestWaitAgentOutput(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "agent output")
	require.NoError(t, closeIssueHTTP(t.Context(), env, pid, ref))

	stdout, _, err := runCLIWithErr(t, env, dir,
		"--agent", "wait", ref, "--poll-interval", waitFastPoll, "--timeout", waitSafetyNet)
	require.NoError(t, err)
	assert.Contains(t, stdout, "OK wait")
	assert.Contains(t, stdout, ref)
	assert.Contains(t, stdout, "reason=closed")
}

func TestWaitJSONOutput(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "json output")
	require.NoError(t, setAttentionHTTP(t.Context(), env, pid, ref, "needs-human", "please look"))

	stdout, _, err := runCLIWithErr(t, env, dir,
		"--json", "wait", ref, "--until", "needs-human", "--poll-interval", waitFastPoll, "--timeout", waitSafetyNet)
	require.NoError(t, err)

	obj := parseWaitJSON(t, stdout)
	assert.False(t, obj.TimedOut)
	assert.Empty(t, obj.Pending)
	require.Len(t, obj.Results, 1)
	assert.Equal(t, ref, obj.Results[0].Ref)
	assert.Equal(t, "attention", obj.Results[0].Reason)
	assert.Equal(t, "needs-human", obj.Results[0].Attention)
	assert.Equal(t, "please look", obj.Results[0].AttentionMsg)
	assert.GreaterOrEqual(t, obj.Results[0].WaitedMs, int64(0))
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

// closeIssueHTTP closes an issue via the daemon's close action using the TUI
// bypass (reason=done, no evidence). Returns an error instead of failing a
// *testing.T so it is safe to call from a background goroutine.
func closeIssueHTTP(ctx context.Context, env *testenv.Env, pid int64, ref string) error {
	return postJSONExpectOK(ctx,
		fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/actions/close", env.URL, pid, ref),
		map[string]any{"actor": "tester", "source": "tui", "reason": "done"}, "")
}

// deleteIssueHTTP soft-deletes an issue via the daemon's delete action,
// supplying the X-Kata-Confirm header the daemon requires. The workspace binds
// the project name "kata", so the confirm value is "DELETE kata#<short_id>".
// After this returns, a GET on the ref yields a permanent 404. Goroutine-safe
// (returns error, no *testing.T).
func deleteIssueHTTP(ctx context.Context, env *testenv.Env, pid int64, ref string) error {
	bs, err := json.Marshal(map[string]any{"actor": "tester"})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/actions/delete", env.URL, pid, ref),
		bytes.NewReader(bs))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Kata-Confirm", "DELETE kata#"+ref)
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // test-only loopback
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("DELETE %s: %d %s", ref, resp.StatusCode, body)
	}
	return nil
}

// setAttentionHTTP patches the work.attention (and optional work.attention_msg)
// metadata keys. It first reads the current revision for the required If-Match
// precondition. Goroutine-safe (returns error, no *testing.T).
func setAttentionHTTP(ctx context.Context, env *testenv.Env, pid int64, ref, value, msg string) error {
	rev, err := issueRevisionHTTP(ctx, env, pid, ref)
	if err != nil {
		return err
	}
	patch := map[string]any{"work.attention": value}
	if msg != "" {
		patch["work.attention_msg"] = msg
	}
	return postJSONExpectOK(ctx,
		fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/metadata", env.URL, pid, ref),
		map[string]any{"actor": "tester", "patch": patch},
		fmt.Sprintf(`"rev-%d"`, rev))
}

// issueRevisionHTTP GETs an issue and returns its current revision.
func issueRevisionHTTP(ctx context.Context, env *testenv.Env, pid int64, ref string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/v1/projects/%d/issues/%s", env.URL, pid, ref), nil)
	if err != nil {
		return 0, err
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // test-only loopback
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("GET issue: %d %s", resp.StatusCode, body)
	}
	var out struct {
		Issue struct {
			Revision int64 `json:"revision"`
		} `json:"issue"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	return out.Issue.Revision, nil
}

// postJSONExpectOK POSTs body as JSON, optionally with an If-Match header, and
// returns an error unless the daemon answers 200.
func postJSONExpectOK(ctx context.Context, url string, body any, ifMatch string) error {
	bs, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(bs))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // test-only loopback
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("POST %s: %d %s", url, resp.StatusCode, respBody)
	}
	return nil
}

func TestWaitRecheck(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		remember, timeout, transient, reply bool
	}{
		{name: "remember first match", remember: true},
		{name: "reopened stays pending", timeout: true},
		{name: "closed again"},
		{name: "failed reread", transient: true},
		{name: "reply after reopen", reply: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, dir, pid := setupCLIWorkspace(t)
			first, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "first", Author: "tester"})
			require.NoError(t, err)
			a := first.ShortID
			b := createIssue(t, env, pid, "second")
			require.NoError(t, closeIssueHTTP(t.Context(), env, pid, a))
			path := fmt.Sprintf("/api/v1/projects/%d/issues/", pid)
			var readsA, readsB atomic.Int32
			waitURL := waitReadProxy(t, env, func(resp *http.Response) error {
				if resp.StatusCode != http.StatusOK {
					return nil
				}
				ctx := resp.Request.Context()
				switch resp.Request.URL.Path {
				case path + b:
					if readsB.Add(1) == 1 {
						return closeIssueHTTP(ctx, env, pid, b)
					}
				case path + a:
					switch readsA.Add(1) {
					case 1:
						if tc.transient {
							return nil
						}
						err := postJSONExpectOK(ctx, env.URL+path+a+"/actions/reopen", map[string]any{"actor": "tester", "source": "tui"}, "")
						if err != nil || !tc.reply {
							return err
						}
						_, err = env.DB.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
							IssueID: first.ID, Actor: "worker",
							Patch: map[string]jsontext.Value{notification.MetadataKey("reader"): jsontext.Value(`{"from":"worker","message":"new","re":"reply"}`)},
						})
						return err
					case 2:
						if tc.transient {
							resp.StatusCode = http.StatusServiceUnavailable
						} else if !tc.timeout && !tc.reply {
							return closeIssueHTTP(ctx, env, pid, a)
						}
					}
				}
				return nil
			})
			args := []string{"--workspace", dir, "wait", a, b, "--all"}
			if !tc.remember {
				args = append(args, "--recheck")
			}
			if tc.reply {
				t.Setenv("KATA_INBOX_USER", "reader")
				args = append(args, "--until", "reply")
			}
			if tc.timeout {
				// Leave four seconds for setup and reads, but no time for a third pass to clear matches.
				args = append(args, "--json", "--poll-interval", "5s", "--timeout", "9s")
			} else {
				args = append(args, "--agent", "--poll-interval", waitFastPoll, "--timeout", waitSafetyNet)
			}
			stdout, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), waitURL), args...)
			if tc.timeout {
				_ = requireCLIError(t, err, ExitWaitTimeout)
				out := parseWaitJSON(t, stdout)
				assert.Equal(t, []string{a}, out.Pending)
				assert.Equal(t, []string{b}, waitResultRefs(out.Results))
				return
			}
			require.NoError(t, err)
			reason := "closed"
			if tc.reply {
				reason = "reply"
			}
			assert.Equal(t, fmt.Sprintf("OK wait %s reason=%s\nOK wait %s reason=closed\n", a, reason, b), stdout)
			if !tc.remember && !tc.reply {
				require.GreaterOrEqual(t, readsA.Load(), int32(3))
			}
		})
	}
}
