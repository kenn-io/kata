package issuecmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/testenv"
)

func fakeEvents() []api.EventEnvelope {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	event := func(id int64, project, issue, kind, actor string) api.EventEnvelope {
		e := api.EventEnvelope{
			EventID: id, Type: kind, ProjectID: 7, ProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4PR", ProjectName: project, Actor: actor,
			HLCPhysicalMS: 1767323045000, HLCCounter: 3, ContentHash: strings.Repeat("a", 64), CreatedAt: at,
		}
		if issue != "" {
			e.IssueShortID, e.IssueUID = &issue, new(fakeIssue(issue, "").UID)
		}
		return e
	}
	return []api.EventEnvelope{
		event(1, "spoke-project", "", "project.created", "system"),
		event(2, "spoke-project", "aaa1", "issue.created", "user-a"),
		event(3, "hub-project", "bbb2", "issue.created", "user-b"),
	}
}

func respondEvents(d *clitest.FakeDaemon, body api.PollEventsBody) {
	d.Respond("GET "+fakeProjectPath+"/events", api.PollEventsResponse{Body: body})
	d.Respond("GET /api/v1/events", api.PollEventsResponse{Body: body})
}

// eventScopes lists the ways to choose events and the route that each one uses.
var eventScopes = []struct {
	name, path string
	args       []string
}{
	{"workspace", fakeProjectPath + "/events", nil},
	{"project id", fakeProjectPath + "/events", []string{"--project-id", "7"}},
	{"all", "/api/v1/events", []string{"--all"}},
}

// Human output leaves out the fields that only replay needs.
func TestEventsOneShotOutput(t *testing.T) {
	for _, scope := range eventScopes {
		t.Run(scope.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondEvents(d, api.PollEventsBody{Events: fakeEvents(), NextAfterID: 3})
			run := func(mode ...string) string { return d.Output(append(append(mode, "events"), scope.args...)...) }

			assert.Equal(t, ""+
				"1       project.created         proj=7    -         by system  2026-01-02T03:04:05Z\n"+
				"2       issue.created           proj=7    aaa1      by user-a  2026-01-02T03:04:05Z\n"+
				"3       issue.created           proj=7    bbb2      by user-b  2026-01-02T03:04:05Z\n", run())
			assert.Equal(t, "OK events count=3 next_after_id=3\n"+
				"- id=1 type=project.created project=spoke-project actor=system\n"+
				"- id=2 type=issue.created project=spoke-project issue=aaa1 actor=user-a\n"+
				"- id=3 type=issue.created project=hub-project issue=bbb2 actor=user-b\n", run("--agent"))

			var got struct {
				Version int `json:"kata_api_version"`
				api.PollEventsBody
			}
			out := run("--json")
			require.NoError(t, json.Unmarshal([]byte(out), &got))
			assert.Equal(t, 1, got.Version)
			assert.Equal(t, fakeEvents(), got.Events)
			assert.Equal(t, int64(3), got.NextAfterID)
			assert.NotContains(t, out, `"hints"`)

			requests := d.Requests(http.MethodGet, scope.path)
			require.Len(t, requests, 3)
			assert.Equal(t, url.Values{"after_id": {"0"}, "limit": {"100"}}, requests[0].Query)
		})
	}
}

func TestEventsOneShotSendsCursorAndLimit(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondEvents(d, api.PollEventsBody{NextAfterID: 40})
	assert.Equal(t, "OK events count=0 next_after_id=40\n", d.Output("--agent", "events", "--after", "40", "--limit", "5"))
	assert.Equal(t, url.Values{"after_id": {"40"}, "limit": {"5"}}, d.Request(http.MethodGet, fakeProjectPath+"/events").Query)
}

// The daemon refuses a cursor that it can no longer continue from. The command
// prints how to resume with the same scope, limit and output.
func TestEventsOneShotResetRequired(t *testing.T) {
	for _, tc := range []struct {
		name           string
		args           []string
		posix, windows string
	}{
		{"workspace", nil, "", ""},
		{"all", []string{"--all", "--limit", "25"}, " --all --limit 25", " '--all' '--limit' '25'"},
		{"project id", []string{"--project-id", "7"}, " --project-id 7", " '--project-id' '7'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondEvents(d, api.PollEventsBody{ResetRequired: true, ResetAfterID: 12, NextAfterID: 12})
			next := func(posixMode, windowsMode string) string {
				if runtime.GOOS == "windows" {
					return "& 'kata' 'events' '--after' '12'" + windowsMode + tc.windows
				}
				return "kata events --after 12" + posixMode + tc.posix
			}
			run := func(mode ...string) string {
				return d.Output(append(append([]string{"events", "--after", "3"}, tc.args...), mode...)...)
			}

			assert.Equal(t, "reset_required: reload current state, then resume with "+next("", "")+"\n", run())
			assert.Equal(t, "OK events reset_required=true reset_after_id=12 next="+cli.AgentValue(next(" --agent", " '--agent'"))+"\n", run("--agent"))
			var got struct {
				Hints []cli.Hint `json:"hints"`
			}
			require.NoError(t, json.Unmarshal([]byte(run("--format", "json")), &got))
			want := next(" --format json", " '--format' 'json'")
			assert.Equal(t, []cli.Hint{{Code: "reset_required", Message: "reload current state, then resume with " + want, Next: want}}, got.Hints)
		})
	}
}

func TestEvents_OneShotJSONResetRequiredHintAndFollowup(t *testing.T) {
	env := testenv.New(t)
	dir, _ := realdaemon.InitLocalBoundWorkspace(t, env, "spoke-project")
	workspace := filepath.Join(t.TempDir(), "reader's workspace")
	require.NoError(t, os.Mkdir(workspace, 0o700))
	ctx := clitest.ContextWithBaseURL(t.Context(), env.URL)

	doomed := realdaemon.CreateIssueViaHTTP(t, env, dir, "doomed")
	realdaemon.CreateIssueViaHTTP(t, env, dir, "survivor")
	_, stderr, err := clitest.ExecuteRootCapture(t, ctx, "--workspace", dir, "purge", doomed, "--force", "--confirm", "PURGE spoke-project#"+doomed)
	require.NoError(t, err, stderr)
	resetID, err := env.DB.PurgeResetCheck(t.Context(), 0, 0)
	require.NoError(t, err)
	require.Positive(t, resetID)

	out, stderr, err := clitest.ExecuteRootCapture(t, ctx, "events", "--project", "spoke-project", "--workspace", workspace, "--as", "example-agent", "--after", "0", "--limit", "50", "--json", "--quiet")
	require.NoError(t, err, stderr)
	assert.Empty(t, stderr)

	var got struct {
		KataAPIVersion int        `json:"kata_api_version"`
		ResetRequired  bool       `json:"reset_required"`
		ResetAfterID   int64      `json:"reset_after_id"`
		NextAfterID    int64      `json:"next_after_id"`
		Events         []any      `json:"events"`
		Hints          []cli.Hint `json:"hints"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, 1, got.KataAPIVersion)
	assert.True(t, got.ResetRequired)
	assert.Equal(t, resetID, got.ResetAfterID)
	assert.Equal(t, resetID, got.NextAfterID)
	assert.Empty(t, got.Events)
	require.Len(t, got.Hints, 1)

	wantNext := "kata events --after " + strconv.FormatInt(resetID, 10) + " --project spoke-project --workspace '" + strings.ReplaceAll(workspace, "'", `'\''`) + "' --json --quiet --limit 50"
	if runtime.GOOS == "windows" {
		wantNext = "& 'kata' 'events' '--after' '" + strconv.FormatInt(resetID, 10) + "' '--project' 'spoke-project' '--workspace' '" + strings.ReplaceAll(workspace, "'", "''") + "' '--json' '--quiet' '--limit' '50'"
	}
	assert.Equal(t, cli.Hint{
		Code:    "reset_required",
		Message: "reload current state, then resume with " + wantNext,
		Next:    wantNext,
	}, got.Hints[0])

	// Running the emitted next command advances past the purge marker and picks up new events.
	afterPurge := realdaemon.CreateIssueViaHTTP(t, env, dir, "after purge")
	followOut, followStderr, err := clitest.ExecuteRootCapture(t, ctx, retryShellArgs(t, got.Hints[0].Next)...)
	require.NoError(t, err, followStderr)
	assert.Empty(t, followStderr)
	var follow struct {
		ResetRequired bool       `json:"reset_required"`
		Hints         []cli.Hint `json:"hints"`
		Events        []struct {
			Type         string  `json:"type"`
			IssueShortID *string `json:"issue_short_id"`
		} `json:"events"`
	}
	require.NoError(t, json.Unmarshal([]byte(followOut), &follow))
	assert.False(t, follow.ResetRequired)
	assert.Empty(t, follow.Hints)
	require.Len(t, follow.Events, 1)
	assert.Equal(t, "issue.created", follow.Events[0].Type)
	require.NotNil(t, follow.Events[0].IssueShortID)
	assert.Equal(t, afterPurge, *follow.Events[0].IssueShortID)
}

func TestEvents_HelpDocumentsResetRequired(t *testing.T) {
	clitest.ResetFlags(t)
	out := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "events", "--help"))
	assert.Contains(t, out, "reset_required")
	assert.Contains(t, out, "no events")
	assert.Contains(t, out, "--after <reset_after_id>")
}

// tailEvents runs --tail until the stream reconnects, which is after it has
// printed all of the first reply. It returns the output and the cursor of each
// connection.
func tailEvents(t *testing.T, frames string, args ...string) (string, []string) {
	t.Helper()
	d := newBoundFakeDaemon(t)
	reconnected := make(chan struct{})
	var calls atomic.Int32
	d.Handle("GET /api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			_, _ = io.WriteString(w, frames)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(reconnected)
		<-r.Context().Done()
	})
	ctx, cancel := context.WithTimeout(d.Context(), 10*time.Second)
	defer cancel()
	tail := realdaemon.StartAsyncCLI(t, ctx, append([]string{"events", "--tail"}, args...)...)
	select {
	case <-reconnected:
	case <-ctx.Done():
		t.Error("tail did not reconnect after the stream ended")
	}
	tail.Stop()
	var cursors []string
	for _, request := range d.Requests(http.MethodGet, "/api/v1/events/stream") {
		assert.Equal(t, url.Values{"project_id": {"7"}}, request.Query)
		cursors = append(cursors, request.Header.Get("Last-Event-ID"))
	}
	return tail.AwaitOutput(func(string) bool { return true }, time.Second), cursors
}

func eventFrame(t *testing.T, event api.EventEnvelope) string {
	t.Helper()
	data, err := json.Marshal(event)
	require.NoError(t, err)
	return fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", event.EventID, event.Type, data)
}

func TestEventsTailPrintsOneLinePerEventAndResumesAfterTheLast(t *testing.T) {
	events := fakeEvents()[1:]
	frames := eventFrame(t, events[0]) + eventFrame(t, events[1])

	out, cursors := tailEvents(t, frames, "--agent", "--last-event-id=1")
	assert.Equal(t, "OK event id=2 type=issue.created issue=aaa1 project=spoke-project actor=user-a\n"+
		"OK event id=3 type=issue.created issue=bbb2 project=hub-project actor=user-b\n", out)
	assert.Equal(t, []string{"1", "3"}, cursors)

	out, _ = tailEvents(t, frames, "--json", "--last-event-id=1")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	require.Len(t, lines, 2)
	for i, line := range lines {
		var got api.EventEnvelope
		require.NoError(t, json.Unmarshal([]byte(line), &got))
		assert.Equal(t, events[i], got)
	}
}

func TestEventsTailFollowsResetRequired(t *testing.T) {
	out, cursors := tailEvents(t, "id: 100\nevent: sync.reset_required\ndata: {\"reset_after_id\":100}\n\n", "--json")
	assert.Equal(t, `{"reset_required":true,"reset_after_id":100}`+"\n", out)
	assert.Equal(t, []string{"", "100"}, cursors)
}

func TestEvents_TailAgentProgressUsesSSEID(t *testing.T) {
	input := strings.Join([]string{
		"id: 42",
		"event: issue.created",
		`data: {"event_id":7,"type":"issue.created","issue_short_id":"abc4","actor":"wesm"}`,
		"",
		"",
	}, "\n")
	var out bytes.Buffer

	res, err := parseSSEStream(bufio.NewReader(strings.NewReader(input)), 0, &out, cli.OutputAgent)

	require.NoError(t, err)
	assert.Equal(t, "OK event id=7 type=issue.created issue=abc4 actor=wesm\n", out.String())
	assert.Equal(t, int64(42), res.Progress.lastID)
}

func TestEvents_TailAgentResetRequired(t *testing.T) {
	input := strings.Join([]string{
		"id: 100",
		"event: sync.reset_required",
		`data: {"reset_after_id":100}`,
		"",
		"",
	}, "\n")
	var out bytes.Buffer

	res, err := parseSSEStream(bufio.NewReader(strings.NewReader(input)), 0, &out, cli.OutputAgent)

	require.NoError(t, err)
	require.NotNil(t, res.Reset)
	assert.Equal(t, int64(100), res.Reset.newCursor)
	assert.Equal(t, "OK events reset_required=true reset_after_id=100\n", out.String())
}

func TestEvents_NegativeAfterRejected(t *testing.T) {
	_, err := realdaemon.RunCmdOutput(t, nil, "events", "--all", "--after=-1")
	ce := clitest.RequireCLIError(t, err, cli.ExitUsage)
	assert.Contains(t, ce.Message, "non-negative")
}

func TestEvents_NegativeLastEventIDRejected(t *testing.T) {
	_, err := realdaemon.RunCmdOutput(t, nil, "events", "--all", "--tail", "--last-event-id=-1")
	ce := clitest.RequireCLIError(t, err, cli.ExitUsage)
	assert.Contains(t, ce.Message, "non-negative")
}

// A 4xx reply will not improve, so the command reports it and does not
// reconnect.
func TestEventsTailFailsFastOn4xx(t *testing.T) {
	d := newFakeDaemon(t)
	respondError(d, "GET /api/v1/events/stream", http.StatusNotFound, api.ErrorBody{Code: "project_not_found", Message: "project not found"})
	ctx, cancel := context.WithTimeout(d.Context(), 5*time.Second)
	defer cancel()
	_, _, err := clitest.ExecuteRootCapture(t, ctx, "events", "--project-id", "99", "--tail")
	require.ErrorIs(t, err, errTerminalHTTP, "the command kept reconnecting")
	require.ErrorContains(t, err, "404")
	assert.Equal(t, url.Values{"project_id": {"99"}}, d.Request(http.MethodGet, "/api/v1/events/stream").Query)
}

// TestEvents_TailRejectsOneShotFlags covers hammer-test finding #6:
// --tail with --limit or --after used to be silently accepted, even
// though those flags are documented as one-shot mode. --limit 1
// still streamed indefinitely. Now both reject as KindUsage.
func TestEvents_TailRejectsOneShotFlags(t *testing.T) {
	for _, args := range [][]string{
		{"events", "--tail", "--limit", "1"},
		{"events", "--tail", "--after", "5"},
	} {
		_, err := realdaemon.RunCmdOutput(t, nil, args...)
		ce := clitest.RequireCLIError(t, err, cli.ExitUsage)
		assert.Equalf(t, cli.KindUsage, ce.Kind, "args %v: wrong kind", args)
	}
}

// TestEvents_OneShotRejectsTailFlag mirrors the symmetric case:
// --last-event-id is documented as --tail-only, so passing it without
// --tail should reject loudly instead of being silently ignored.
func TestEvents_OneShotRejectsTailFlag(t *testing.T) {
	_, err := realdaemon.RunCmdOutput(t, nil, "events", "--last-event-id", "5")
	_ = clitest.RequireCLIError(t, err, cli.ExitUsage)
}

// TestEvents_OneShotRejectsNonPositiveLimit: parallel to list/ready,
// --limit 0/-1 in one-shot mode rejects with KindValidation. Search
// has the same check after hammer-test #5.
func TestEvents_OneShotRejectsNonPositiveLimit(t *testing.T) {
	for _, lim := range []string{"0", "-1"} {
		_, err := realdaemon.RunCmdOutput(t, nil, "events", "--limit", lim)
		_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	}
}

// Federated event actors carry a connection suffix; event labels show the name.
func TestEventsFederatedActorDisplay(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	const actor = "Ana [member:" + id + "; enrollment:" + id + "]"
	wire := []byte(`{"events":[{"event_id":7,"type":"issue.created","project_id":1,"project_name":"example-project","issue_short_id":"abc4","actor":"` + actor + `","created_at":"2026-01-02T03:04:05Z"}],"next_after_id":7}`)

	t.Run("human", func(t *testing.T) {
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		require.NoError(t, printEventsHuman(cmd, wire))
		assert.Contains(t, out.String(), "by Ana  2026-01-02T03:04:05Z")
		assert.NotContains(t, out.String(), "member:")
	})
	t.Run("agent", func(t *testing.T) {
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		require.NoError(t, printEventsAgent(cmd, wire))
		assert.Contains(t, out.String(), "- id=7 type=issue.created project=example-project issue=abc4 actor=Ana\n")
	})
	t.Run("stream", func(t *testing.T) {
		input := "id: 7\nevent: issue.created\n" +
			`data: {"event_id":7,"type":"issue.created","issue_short_id":"abc4","actor":"` + actor + `"}` + "\n\n"
		var out bytes.Buffer
		_, err := parseSSEStream(bufio.NewReader(strings.NewReader(input)), 0, &out, cli.OutputAgent)
		require.NoError(t, err)
		assert.Equal(t, "OK event id=7 type=issue.created issue=abc4 actor=Ana\n", out.String())
	})
	t.Run("stream_json_stays_raw", func(t *testing.T) {
		input := "id: 7\nevent: issue.created\n" +
			`data: {"event_id":7,"type":"issue.created","actor":"` + actor + `"}` + "\n\n"
		var out bytes.Buffer
		_, err := parseSSEStream(bufio.NewReader(strings.NewReader(input)), 0, &out, cli.OutputJSON)
		require.NoError(t, err)
		assert.Contains(t, out.String(), actor)
	})
}

func TestEventsTailBusyKeepsReconnecting(t *testing.T) {
	var calls atomic.Int32
	connected := make(chan struct{}, 1)
	// Three full BusyRetry cycles (12 busy responses) guarantee that falling
	// back to exponential backoff (1s+2s+4s, min 3.5s with jitter) would miss
	// the 3s caller deadline while honoring Retry-After: 0 reconnects at once.
	server := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 12 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			_, _ = w.Write([]byte("Rate exceeded."))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		connected <- struct{}{}
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	clitest.ResetFlags(t)
	ctx, cancel := context.WithTimeout(clitest.ContextWithBaseURL(t.Context(), server.URL), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := clitest.ExecuteRootCapture(t, ctx, "events", "--tail", "--project-id", "1")
		done <- err
	}()
	select {
	case <-connected:
		assert.EqualValues(t, 13, calls.Load())
		cancel()
	case <-ctx.Done():
		t.Error("stream did not reconnect after busy retries")
	}
	err := <-done
	assert.NotErrorIs(t, err, errTerminalHTTP)
}

func TestEvents_TailLastEventIDAheadOfHeadResetsAndDeliversNewEvents(t *testing.T) {
	t.Run("agent", func(t *testing.T) {
		env := testenv.New(t)
		dir := clitest.InitBoundWorkspace(t, env.URL, "https://github.com/example/kata.git")
		head, err := env.DB.MaxEventID(t.Context())
		require.NoError(t, err)
		require.Positive(t, head)

		ctx, cancel := context.WithTimeout(clitest.ContextWithBaseURL(t.Context(), env.URL), 5*time.Second)
		defer cancel()
		a := realdaemon.StartAsyncCLI(t, ctx, "--workspace", dir, "--agent", "events", "--tail", "--last-event-id", clitest.Itoa(head+1000))
		defer a.Stop()

		wantReset := "OK events reset_required=true reset_after_id=" + clitest.Itoa(head)
		out := a.AwaitOutput(func(s string) bool {
			return strings.Contains(s, wantReset+"\n")
		}, 2*time.Second)
		assert.Contains(t, out, wantReset)

		probe := realdaemon.CreateIssueViaHTTP(t, env, dir, "probe")
		out = a.AwaitOutput(func(s string) bool {
			return strings.Contains(s, "issue="+probe)
		}, 2*time.Second)
		assert.Contains(t, out, "OK event id="+clitest.Itoa(head+1)+" type=issue.created issue="+probe)
	})

	t.Run("json_empty_daemon", func(t *testing.T) {
		env := testenv.New(t)

		ctx, cancel := context.WithTimeout(clitest.ContextWithBaseURL(t.Context(), env.URL), 5*time.Second)
		defer cancel()
		a := realdaemon.StartAsyncCLI(t, ctx, "events", "--all", "--tail", "--json", "--last-event-id", "1000")
		defer a.Stop()

		out := a.AwaitOutput(func(s string) bool {
			return strings.Contains(s, `"reset_required":true,"reset_after_id":0`)
		}, 2*time.Second)
		assert.Contains(t, out, `"reset_required":true,"reset_after_id":0`)

		dir := clitest.InitBoundWorkspace(t, env.URL, "https://github.com/example/kata.git")
		probe := realdaemon.CreateIssueViaHTTP(t, env, dir, "probe")
		out = a.AwaitOutput(func(s string) bool {
			return strings.Contains(s, `"issue_short_id":"`+probe+`"`)
		}, 2*time.Second)
		assert.Contains(t, out, `"type":"issue.created"`)
		assert.Contains(t, out, `"issue_short_id":"`+probe+`"`)
	})
}

// A stream that goes silent, without even heartbeats, must end so the tail
// reconnects and delivers events from a healthy stream.
func TestEventsTailReconnectsAfterSilentStream(t *testing.T) {
	previous := sseIdleTimeout
	sseIdleTimeout = 200 * time.Millisecond
	t.Cleanup(func() { sseIdleTimeout = previous })
	var calls atomic.Int32
	delivered := make(chan struct{}, 1)
	server := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		switch calls.Add(1) {
		case 1: // silent: headers only, then nothing
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case 2: // healthy: one event, then a clean end
			_, _ = w.Write([]byte("id: 7\nevent: issue.created\ndata: {\"event_id\":7,\"marker\":\"after-silence\"}\n\n"))
		default: // the tail reconnects only after it has handled the event
			select {
			case delivered <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		}
	}))
	t.Cleanup(server.Close)
	clitest.ResetFlags(t)
	ctx, cancel := context.WithTimeout(clitest.ContextWithBaseURL(t.Context(), server.URL), 10*time.Second)
	defer cancel()
	type result struct {
		stdout string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		stdout, _, err := clitest.ExecuteRootCapture(t, ctx, "events", "--tail", "--project-id", "1")
		done <- result{stdout, err}
	}()
	select {
	case <-delivered:
		cancel()
	case <-ctx.Done():
		t.Error("tail did not reconnect after the silent stream")
	}
	res := <-done
	require.NoError(t, res.err)
	assert.Contains(t, res.stdout, "after-silence")
}

// Heartbeats alone keep a tail stream open past the idle limit: the event sent
// after them arrives on the first connection, before any reconnect.
func TestEventsTailHeartbeatsKeepStreamOpen(t *testing.T) {
	previous := sseIdleTimeout
	sseIdleTimeout = time.Second
	t.Cleanup(func() { sseIdleTimeout = previous })
	var calls atomic.Int32
	var eventSent atomic.Bool
	reconnected := make(chan bool, 1)
	server := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		if calls.Add(1) > 1 {
			select {
			case reconnected <- eventSent.Load():
			default:
			}
			<-r.Context().Done()
			return
		}
		// Six heartbeats 200 ms apart span longer than the 1 s idle limit.
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for range 6 {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
			}
			_, _ = w.Write([]byte(": heartbeat\n\n"))
			w.(http.Flusher).Flush()
		}
		_, _ = w.Write([]byte("id: 7\nevent: issue.created\ndata: {\"event_id\":7,\"marker\":\"after-heartbeats\"}\n\n"))
		w.(http.Flusher).Flush()
		eventSent.Store(true)
	}))
	t.Cleanup(server.Close)
	clitest.ResetFlags(t)
	ctx, cancel := context.WithTimeout(clitest.ContextWithBaseURL(t.Context(), server.URL), 10*time.Second)
	defer cancel()
	type result struct {
		stdout string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		stdout, _, err := clitest.ExecuteRootCapture(t, ctx, "events", "--tail", "--project-id", "1")
		done <- result{stdout, err}
	}()
	select {
	case sent := <-reconnected:
		assert.True(t, sent, "the first stream ended during heartbeats")
	case <-ctx.Done():
		t.Error("tail did not reconnect after the stream ended")
	}
	cancel()
	res := <-done
	require.NoError(t, res.err)
	assert.Contains(t, res.stdout, "after-heartbeats")
}
