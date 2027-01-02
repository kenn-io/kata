package issuecmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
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
	"go.kenn.io/kata/internal/cli/projectcmd"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestMoveBatchUnknownStopsNewRowsAndFinishesInflight(t *testing.T) {
	first, second, third := fakeStoredIssue("aaa1", "first"), fakeStoredIssue("bbb2", "second"), fakeStoredIssue("ccc3", "third")
	started := make(chan struct{})
	release := make(chan struct{})
	d := newBatchFakeDaemon(t, map[string]http.HandlerFunc{
		"POST " + movePath("aaa1"): func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "gateway timeout", http.StatusRequestTimeout)
		},
		"POST " + movePath("bbb2"): func(w http.ResponseWriter, _ *http.Request) {
			close(started)
			<-release
			clitest.WriteJSON(w, http.StatusOK, movedReply(second, "gbbb2").Body)
		},
	}, first, second, third)
	a := cli.DaemonAPI{Ctx: t.Context(), BaseURL: d.URL, Client: http.DefaultClient}
	client, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	require.NoError(t, err)
	projects, err := projectcmd.LoadProjectRefs(a)
	require.NoError(t, err)
	var halt atomic.Bool
	prepare := func(issue db.Issue, result *moveBatchResult) *moveBatchPrepared {
		*result = moveBatchResult{Result: "unattempted"}
		prepared := resolveMoveBatchOne(a, client, projects, "", nil, moveBatchRow{Ref: fakeProjectName + "#" + issue.ShortID, Target: fakeTargetName}, result, &halt)
		require.NotNil(t, prepared)
		return prepared
	}
	var inflight, unknown, next moveBatchResult
	preparedSecond, preparedFirst, preparedThird := prepare(second, &inflight), prepare(first, &unknown), prepare(third, &next)
	ready := make(chan struct{}, 5)
	var scheduledAfterHalt atomic.Int32
	runMoveBatchJobs(a, &halt, 8, func(i int) {
		switch i {
		case 0:
			for range 5 {
				<-ready
			}
			<-started
			moveBatchOne(a, client, preparedFirst, &unknown, "tester", true, &halt)
			close(release)
		case 1:
			ready <- struct{}{}
			moveBatchOne(a, client, preparedSecond, &inflight, "tester", true, &halt)
		case 2, 3, 4, 5:
			ready <- struct{}{}
			<-release
		case 7:
			scheduledAfterHalt.Add(1)
			moveBatchOne(a, client, preparedThird, &next, "tester", true, &halt)
		}
	})
	require.Zero(t, scheduledAfterHalt.Load())
	require.Equal(t, "unknown", unknown.Result)
	require.Equal(t, "unattempted", next.Result)
	require.Equal(t, "moved", inflight.Result)
	// A row that a worker already holds is not sent after the halt either.
	moveBatchOne(a, client, preparedThird, &next, "tester", true, &halt)
	require.Equal(t, "unattempted", next.Result)
	require.Len(t, moveRequests(d, first), 1)
	require.Empty(t, moveRequests(d, third))
}

func TestMoveBatchCancelMarksOnlyDispatchedMovesUnknown(t *testing.T) {
	started := make(chan struct{}, 12)
	var issues []db.Issue
	var refs []string
	hold := map[string]http.HandlerFunc{}
	for i := range 12 {
		issue := fakeStoredIssue(fmt.Sprintf("aa%02d", i), "issue")
		issues, refs = append(issues, issue), append(refs, issue.UID)
		hold["POST "+movePath(issue.UID)] = func(_ http.ResponseWriter, r *http.Request) {
			started <- struct{}{}
			<-r.Context().Done()
		}
	}
	d := newBatchFakeDaemon(t, hold, issues...)
	ctx, cancel := context.WithCancel(d.Context())
	defer cancel()
	go func() {
		select {
		case <-started:
			cancel()
		case <-ctx.Done():
		}
	}()
	reply, _, err := runMoveBatchJSONIn(ctx, t, fakeTargetName, "--refs-from", writeRefs(t, refs...))
	require.Error(t, err)
	require.Len(t, reply.Results, len(refs))
	var unknown, unattempted int
	for _, r := range reply.Results {
		switch r.Result {
		case "unknown":
			unknown++
		case "unattempted":
			unattempted++
			require.Equal(t, "not sent; safe to rerun", r.Hint)
		default:
			t.Fatalf("unexpected result: %+v", r)
		}
	}
	require.Positive(t, unknown)
	require.Positive(t, unattempted)
}

func TestMoveBatchFileParsingLimit(t *testing.T) {
	rows, err := parseRefsFrom(strings.NewReader("\ufeffsource#abc4\nsource#def5\tother\n"), "target")
	require.NoError(t, err)
	require.Equal(t, []moveBatchRow{{Ref: "source#abc4", Target: "target"}, {Ref: "source#def5", Target: "other"}}, rows)
	input := strings.Repeat("source#abc4\n", 5001) + strings.Repeat("x", 100000)
	reader := strings.NewReader(input)
	_, err = parseRefsFrom(reader, "target")
	require.ErrorContains(t, err, "at most 5000 items")
	require.Less(t, len(input)-reader.Len(), len(input)/2)
}

func TestMoveBatchGatewayAndResponseOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply http.HandlerFunc
	}{
		{"lost response", dropConnection},
		{"gateway envelope", jsonReply(http.StatusInternalServerError, fakeError(http.StatusInternalServerError, "unavailable", "try later"))},
		{"malformed success", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `<html>gateway</html>`) }},
		{"another issue", jsonReply(http.StatusOK, movedReply(fakeStoredIssue("def5", "other"), "def5").Body)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issue := fakeStoredIssue("abc4", "issue")
			d := newBatchFakeDaemon(t, map[string]http.HandlerFunc{"POST " + movePath("abc4"): tc.reply}, issue)
			// The fake daemon fails the test if the command posts the comment.
			reply, _, err := runMoveBatchJSON(t, d, "--workspace", d.Dir, fakeTargetName, "--refs-from", writeRefs(t, "example-project#abc4"), "--comment", "moved")
			require.Equal(t, cli.ExitDaemonUnavail, cli.ExitCodeForErr(err, true))
			show := func(projectID int64) string {
				return fmt.Sprintf("kata show %s --project %d --json --workspace %s", issue.UID, projectID, cli.ShellQuote(d.Dir))
			}
			assert.Equal(t, []moveBatchResult{{
				Ref: "example-project#abc4", UID: issue.UID, Target: fakeTargetName, Result: "unknown",
				Hint: "outcome unconfirmed; inspect the target with " + show(fakeTargetID) + " and the source with " + show(fakeProjectID) +
					". Check move history before retrying if the issue may have moved more than once.",
			}}, reply.Results)
		})
	}
}

// A project can have a number as its name. The number before # is that name, not
// the ID of another project.
func TestMoveBatchNumericSourceName(t *testing.T) {
	issue := fakeStoredIssue("abc4", "issue")
	var list api.ListProjectsResponse
	list.Body.Projects = []api.ProjectOut{
		fakeProject(fakeProjectID, "01HZNQ7VFPK1XGD8R5MABCD4PR", strconv.FormatInt(fakeTargetID, 10)),
		fakeProject(fakeTargetID, fakeTargetUID, fakeTargetName),
	}
	d := newBatchFakeDaemon(t, map[string]http.HandlerFunc{"GET /api/v1/projects": jsonReply(http.StatusOK, list.Body)}, issue)
	reply, _, err := runMoveBatchJSON(t, d, fakeTargetName, "--refs-from", writeRefs(t, strconv.FormatInt(fakeTargetID, 10)+"#abc4"))
	require.NoError(t, err)
	require.Equal(t, moveBatchSummary{Moved: 1}, reply.Summary)
	require.Len(t, d.Requests("POST", movePath("abc4")), 1)
}

func TestMoveBatchSendsEachIssueAlone(t *testing.T) {
	first, second := fakeStoredIssue("aaa1", "first"), fakeStoredIssue("bbb2", "second", func(i *db.Issue) { i.Revision = 4 })
	d := newBatchFakeDaemon(t, nil, first, second)
	reply, _, err := runMoveBatchJSON(t, d, "--as", "worker", first.UID, "example-project#bbb2", fakeTargetName)
	require.NoError(t, err)
	assert.Equal(t, moveBatchReply{Summary: moveBatchSummary{Moved: 2}, Results: []moveBatchResult{
		{Ref: first.UID, UID: first.UID, Target: fakeTargetName, Result: "moved", To: "target-project#gaaa1", EventID: 41},
		{Ref: "example-project#bbb2", UID: second.UID, Target: fakeTargetName, Result: "moved", To: "target-project#gbbb2", EventID: 41},
	}}, reply)
	for path, ifMatch := range map[string]string{movePath(first.UID): `"rev-1"`, movePath("bbb2"): `"rev-4"`} {
		sent := d.Request("POST", path)
		assert.JSONEq(t, `{"actor":"worker","single":true,"to_project_uid":"`+fakeTargetUID+`"}`, string(sent.Body))
		assert.Equal(t, ifMatch, sent.Header.Get("If-Match"))
	}
}

func TestMoveBatchDuplicateUIDAndLookupOutage(t *testing.T) {
	issue := fakeStoredIssue("abc4", "issue")
	for _, tc := range []struct {
		name, secondTarget string
		overrides          map[string]http.HandlerFunc
		results            [2]string
		moves              int
	}{
		{"duplicate", fakeTargetName, nil, [2]string{"moved", "refused"}, 1},
		{"conflict", "other-project", nil, [2]string{"refused", "refused"}, 0},
		{"transport", "other-project", map[string]http.HandlerFunc{"GET /api/v1/issues/" + issue.UID: dropConnection}, [2]string{"unattempted", "unattempted"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBatchFakeDaemon(t, tc.overrides, issue)
			reply, _, err := runMoveBatchJSON(t, d, "--refs-from", writeRefs(t, issue.UID+"\t"+fakeTargetName, "example-project#abc4\t"+tc.secondTarget))
			require.Error(t, err)
			require.Len(t, reply.Results, 2)
			assert.Equal(t, tc.results, [2]string{reply.Results[0].Result, reply.Results[1].Result})
			assert.Len(t, moveRequests(d, issue), tc.moves)
			if tc.name == "transport" {
				assert.NotEmpty(t, reply.Results[0].Message)
				assert.Equal(t, "not sent; safe to rerun", reply.Results[0].Hint)
			} else {
				assert.Equal(t, "duplicate_ref", reply.Results[1].Code)
			}
		})
	}
}

func TestMoveBatchCommentFailureVisibleInRowAndQuiet(t *testing.T) {
	issue := fakeStoredIssue("abc4", "issue")
	comments := fakeIssuePathIn(fakeTargetID, issue.UID) + "/comments"
	for _, quiet := range []bool{false, true} {
		t.Run(strconv.FormatBool(quiet), func(t *testing.T) {
			d := newBatchFakeDaemon(t, nil, issue)
			d.RespondStatus("POST "+comments, http.StatusInternalServerError, fakeError(http.StatusInternalServerError, "unavailable", "unavailable"))
			args := []string{"--workspace", d.Dir, "--as", "test-actor", strconv.FormatInt(fakeTargetID, 10), "--refs-from", writeRefs(t, issue.UID), "--comment", "routed", "--teammate", "test-teammate"}
			var stderr string
			var err error
			var reply moveBatchReply
			if quiet {
				_, stderr, err = clitest.ExecuteRootCapture(t, d.Context(), append([]string{"--quiet", "move"}, args...)...)
			} else {
				reply, _, err = runMoveBatchJSON(t, d, args...)
			}
			require.Error(t, err)
			sent := d.Request("POST", comments)
			assert.JSONEq(t, `{"actor":"test-actor","body":"routed","teammate":"test-teammate"}`, string(sent.Body))
			key := sent.Header.Get("Idempotency-Key")
			require.NotEmpty(t, key)
			retry := fmt.Sprintf("kata comment %s --project %d --body ... --idempotency-key %s --workspace %s --as test-actor --teammate test-teammate", issue.UID, fakeTargetID, key, cli.ShellQuote(d.Dir))
			if quiet {
				assert.Contains(t, stderr, retry)
				return
			}
			require.Len(t, reply.Results, 1)
			assert.Equal(t, "moved", reply.Results[0].Result)
			assert.Contains(t, reply.Results[0].Message, "comment failed")
			assert.Equal(t, "retry with: "+retry, reply.Results[0].Hint)
		})
	}
}

func TestMoveBatchCommentsRunWithBoundedConcurrency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		requests := make(chan *http.Request, 8)
		bodies := make(chan string, 8)
		client := &http.Client{Transport: clitest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			requests <- r
			bodies <- string(body)
			<-release
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
		})}
		results := make([]moveBatchResult, 8)
		for i := range results {
			results[i] = moveBatchResult{Result: "moved", UID: fmt.Sprintf("issue-%d", i), targetID: 42}
		}
		done := make(chan error, 1)
		go func() {
			done <- postMoveBatchComments(NewMoveCmd(), cli.DaemonAPI{Ctx: t.Context(), BaseURL: "http://daemon.example", Client: client}, results, "tester", "moved", "")
		}()
		synctest.Wait()
		if got := len(requests); got != 6 {
			t.Errorf("comments in flight = %d, want 6", got)
		}
		close(release)
		require.NoError(t, <-done)
		require.Len(t, requests, 8)
		seen := make(map[string]bool)
		for range results {
			r := <-requests
			require.Equal(t, http.MethodPost, r.Method)
			seen[r.URL.Path] = true
			require.JSONEq(t, `{"actor":"tester","body":"moved"}`, <-bodies)
		}
		for i := range results {
			require.True(t, seen[fmt.Sprintf("/api/v1/projects/42/issues/issue-%d/comments", i)])
		}
	})
}

func TestMoveBatchInvalidDefaultTargetWithRowOverrides(t *testing.T) {
	issue := fakeStoredIssue("abc4", "issue")
	d := newBatchFakeDaemon(t, nil, issue)
	_, _, err := runMoveBatchJSON(t, d, "missing-project", "--refs-from", writeRefs(t, issue.UID+"\t"+fakeTargetName))
	require.NoError(t, err)
	var sent api.MoveIssueRequest
	d.Request("POST", movePath(issue.UID)).Decode(t, &sent.Body)
	require.Equal(t, fakeTargetUID, sent.Body.ToProjectUID)
}

// The folder still has an old name, which another project may use by now. The
// daemon finds the project by the folder's alias, and the command must use the
// name that it returns.
func TestMoveBatchBareRefFollowsWorkspaceAlias(t *testing.T) {
	d := newBatchFakeDaemon(t, nil, fakeStoredIssue("abc4", "issue"))
	require.NoError(t, config.WriteProjectConfig(d.Dir, "other-project"))
	respondResolve(d, fakeProjectName)
	_, _, err := runMoveBatchJSON(t, d, "--workspace", d.Dir, fakeTargetName, "--refs-from", writeRefs(t, "abc4"))
	require.NoError(t, err)
	var sent api.ResolveProjectRequest
	d.Request("POST", "/api/v1/projects/resolve").Decode(t, &sent.Body)
	assert.Equal(t, "other-project", sent.Body.Name)
	require.NotNil(t, sent.Body.Alias)
	assert.Equal(t, "local", sent.Body.Alias.Kind)
	assert.Len(t, d.Requests("POST", movePath("abc4")), 1)
}

func TestMoveBatchRefusalOutput(t *testing.T) {
	issue := fakeStoredIssue("abc4", "issue")
	const refusal = `code=invalid_ref message="use project#id or the issue UID; bare short IDs require --project or a bound workspace"`
	moved := "- ref=" + issue.UID + " result=moved uid=" + issue.UID + " target=target-project to=target-project#gabc4\n"
	for _, tc := range []struct{ flag, stdout, stderr string }{
		{"--agent", "OK move-batch requested=2 moved=1 refused=1 unknown=0 unattempted=0 includes_descendants=false\n" + moved + "- ref=invalid result=refused " + refusal + "\n", "some issues were refused"},
		{"--quiet", "Move batch (listed issues only; descendants excluded): 1 moved, 1 refused, 0 unknown, 0 unattempted\n- ref=invalid result=refused " + refusal + "\n", ""},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			d := newBatchFakeDaemon(t, nil, issue)
			out, stderr, err := clitest.ExecuteRootCapture(t, d.Context(), "move", fakeTargetName, "--refs-from", writeRefs(t, issue.UID, "invalid"), tc.flag)
			assert.Equal(t, cli.ExitConflict, cli.ExitCodeForErr(err, true))
			assert.Equal(t, tc.stdout, out)
			if tc.stderr == "" {
				assert.Empty(t, stderr)
			} else {
				assert.Contains(t, stderr, tc.stderr)
			}
		})
	}
	t.Run("--json", func(t *testing.T) {
		reply, stderr, err := runMoveBatchJSON(t, newBatchFakeDaemon(t, nil, issue), fakeTargetName, "--refs-from", writeRefs(t, issue.UID, "invalid"))
		assert.Equal(t, cli.ExitConflict, cli.ExitCodeForErr(err, true))
		assert.Equal(t, moveBatchSummary{Moved: 1, Refused: 1}, reply.Summary)
		require.Len(t, reply.Results, 2)
		assert.Equal(t, "refused", reply.Results[1].Result)
		assert.Contains(t, stderr, "some issues were refused")
	})
	t.Run("--quiet without a refusal", func(t *testing.T) {
		out, stderr, err := clitest.ExecuteRootCapture(t, newBatchFakeDaemon(t, nil, issue).Context(), "move", fakeTargetName, "--refs-from", writeRefs(t, issue.UID), "--quiet")
		require.NoError(t, err)
		assert.Empty(t, out)
		assert.Empty(t, stderr)
	})
}

func TestMoveBatchLookupOutageOutput(t *testing.T) {
	issue := fakeStoredIssue("abc4", "issue")
	for _, cancelled := range []bool{false, true} {
		t.Run("cancelled="+strconv.FormatBool(cancelled), func(t *testing.T) {
			var cancel context.CancelFunc
			d := newBatchFakeDaemon(t, map[string]http.HandlerFunc{"GET /api/v1/issues/" + issue.UID: func(w http.ResponseWriter, _ *http.Request) {
				if cancelled {
					cancel()
				}
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			}}, issue)
			ctx, stop := context.WithCancel(d.Context())
			defer stop()
			cancel = stop
			out, stderr, err := clitest.ExecuteRootCapture(t, ctx, "move", fakeTargetName, "--refs-from", writeRefs(t, issue.UID))
			assert.Equal(t, cli.ExitDaemonUnavail, cli.ExitCodeForErr(err, true))
			assert.Contains(t, out, "0 unknown, 1 unattempted")
			// The printed summary already says how many rows were not sent.
			assert.NotContains(t, stderr, "1 rows not attempted")
			if cancelled {
				assert.Contains(t, stderr, "batch move cancelled")
			}
			assert.Empty(t, moveRequests(d, issue))
		})
	}
}

func TestMoveBatchReportsAFailedWrite(t *testing.T) {
	issue := fakeStoredIssue("abc4", "issue")
	for _, tc := range []struct {
		name, want string
		exit       int
		refs       []string
		overrides  map[string]http.HandlerFunc
	}{
		{"refused", clitest.ErrCLISearchWrite.Error(), cli.ExitConflict, []string{issue.UID, "invalid"}, nil},
		// Without a summary on screen, the error has to give the count.
		// An invalid second row could be refused or left unattempted when the lookup fails.
		{"unsent", "1 rows not attempted", cli.ExitDaemonUnavail, []string{issue.UID}, map[string]http.HandlerFunc{
			"GET /api/v1/issues/" + issue.UID: jsonReply(http.StatusServiceUnavailable, fakeError(http.StatusServiceUnavailable, "unavailable", "unavailable")),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBatchFakeDaemon(t, tc.overrides, issue)
			args := []string{"move", fakeTargetName, "--refs-from", writeRefs(t, tc.refs...)}
			cmd := clitest.NewRootCmd()
			cmd.SetOut(clitest.CLISearchErrorWriter{})
			cmd.SetErr(io.Discard)
			cmd.SetArgs(args)
			err := cmd.ExecuteContext(d.Context())
			require.ErrorIs(t, err, clitest.ErrCLISearchWrite)
			assert.Equal(t, tc.exit, cli.ExitCodeForErr(err, true))
			var stderr bytes.Buffer
			cli.EmitRootError(&stderr, cmd, args, err, cli.RunEEntered)
			assert.Contains(t, stderr.String(), tc.want)
		})
	}
}

func TestMoveBatchAllowsLongRunningRequest(t *testing.T) {
	t.Setenv("KATA_HTTP_TIMEOUT", "100ms")
	synctest.Test(t, func(t *testing.T) {
		first, second := fakeStoredIssue("aaa1", "first"), fakeStoredIssue("bbb2", "second")
		slowMove := func(issue db.Issue, newShortID string) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(300 * time.Millisecond)
				clitest.WriteJSON(w, http.StatusOK, movedReply(issue, newShortID).Body)
			}
		}
		d := newBatchFakeDaemon(t, map[string]http.HandlerFunc{
			"POST " + movePath("aaa1"): slowMove(first, "gaaa1"),
			"POST " + movePath("bbb2"): slowMove(second, "gbbb2"),
		}, first, second)

		reply, _, err := runMoveBatchJSON(t, d, fakeProjectName+"#aaa1", fakeProjectName+"#bbb2", fakeTargetName)
		require.NoError(t, err)
		assert.Equal(t, moveBatchSummary{Moved: 2}, reply.Summary)
	})
}

func TestMoveBatchSurfacesWarningsAcrossModes(t *testing.T) {
	const warning = "this task stays on this computer; target-project cannot reconnect until you move it back. To share it, create a new task after reconnecting."
	issue := fakeStoredIssue("abc4", "issue")
	warnReply := movedReply(issue, "gabc4")
	warnReply.Body.Warnings = []string{warning}
	overrides := map[string]http.HandlerFunc{
		"POST " + movePath(issue.UID): jsonReply(http.StatusOK, warnReply.Body),
	}

	reply, _, err := runMoveBatchJSON(t, newBatchFakeDaemon(t, overrides, issue), fakeTargetName, "--refs-from", writeRefs(t, issue.UID))
	require.NoError(t, err)
	require.Len(t, reply.Results, 1)
	assert.Equal(t, []string{warning}, reply.Results[0].Warnings)

	for _, flag := range []string{"", "--agent", "--quiet"} {
		t.Run("flag="+flag, func(t *testing.T) {
			args := []string{"move", fakeTargetName, "--refs-from", writeRefs(t, issue.UID)}
			if flag != "" {
				args = append(args, flag)
			}
			out, stderr, err := clitest.ExecuteRootCapture(t, newBatchFakeDaemon(t, overrides, issue).Context(), args...)
			require.NoError(t, err)
			assert.Empty(t, stderr)
			assert.Contains(t, out, `warning="`+warning+`"`)
		})
	}
}
