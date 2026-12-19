package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/testenv"
)

func TestEvents_OneShotPlainOutput(t *testing.T) {
	f := newCLIFixture(t)
	createIssueViaHTTP(t, f.env, f.dir, "first")
	createIssueViaHTTP(t, f.env, f.dir, "second")

	require.NoError(t, f.execute("events"))

	out := f.buf.String()
	assert.Contains(t, out, "project.created")
	assert.Contains(t, out, "issue.created")
	lines := 0
	for l := range strings.SplitSeq(out, "\n") {
		if strings.TrimSpace(l) != "" {
			lines++
		}
	}
	assert.Equal(t, 3, lines)
}

func TestEventsHumanOutputDoesNotExposeReplayInternals(t *testing.T) {
	f := newCLIFixture(t)
	createIssueViaHTTP(t, f.env, f.dir, "first")

	require.NoError(t, f.execute("events"))

	out := f.buf.String()
	lower := strings.ToLower(out)
	assert.NotContains(t, lower, "hlc")
	assert.NotContains(t, lower, "content_hash")
	assert.NotContains(t, strings.ToLower(out), "federation")
}

func TestEvents_OneShotJSON(t *testing.T) {
	f := newCLIFixture(t)
	createIssueViaHTTP(t, f.env, f.dir, "only")

	require.NoError(t, f.execute("events", "--json"))

	var b struct {
		KataAPIVersion int `json:"kata_api_version"`
		Events         []struct {
			EventID     int64   `json:"event_id"`
			Type        string  `json:"type"`
			ProjectUID  string  `json:"project_uid"`
			IssueUID    *string `json:"issue_uid"`
			ContentHash string  `json:"content_hash"`
		} `json:"events"`
		NextAfterID int64 `json:"next_after_id"`
	}
	assert.Contains(t, f.buf.String(), `"hlc_physical_ms"`)
	assert.Contains(t, f.buf.String(), `"content_hash"`)
	require.NoError(t, json.Unmarshal(f.buf.Bytes(), &b))
	assert.Equal(t, 1, b.KataAPIVersion)
	require.Len(t, b.Events, 2)
	assert.Equal(t, "project.created", b.Events[0].Type)
	assert.NotEmpty(t, b.Events[0].ProjectUID)
	assert.Nil(t, b.Events[0].IssueUID)
	assert.Regexp(t, `^[a-f0-9]{64}$`, b.Events[0].ContentHash)
	assert.Equal(t, "issue.created", b.Events[1].Type)
	require.NotNil(t, b.Events[1].IssueUID)
	assert.NotEmpty(t, *b.Events[1].IssueUID)
	assert.NotContains(t, f.buf.String(), `"hints"`)
	assert.Equal(t, int64(2), b.NextAfterID)
}

func TestEvents_OneShotAgentOutput(t *testing.T) {
	env, dir := setupCLIEnv(t)
	first := runCLI(t, env, dir, "--quiet", "--as", "user-a", "create", "first")
	second := runCLI(t, env, dir, "--quiet", "--as", "user-a", "create", "second")

	out := runCLI(t, env, dir, "--agent", "events")

	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 4, "agent output should be header plus one row per event: %q", out)
	assert.Equal(t, "OK events count=3 next_after_id=3", lines[0])
	assert.Equal(t, "- id=1 type=project.created project=kata actor=system", lines[1])
	assert.Equal(t, "- id=2 type=issue.created project=kata issue="+first+" actor=user-a", lines[2])
	assert.Equal(t, "- id=3 type=issue.created project=kata issue="+second+" actor=user-a", lines[3])
}

func TestEvents_OneShotAgentResetRequired(t *testing.T) {
	env, dir := setupCLIEnv(t)
	short := createIssueViaHTTP(t, env, dir, "doomed")

	runCLI(t, env, dir, "purge", short, "--force", "--confirm", "PURGE kata#"+short)

	out := runCLI(t, env, dir, "--agent", "events", "--after", "0")

	resetID, err := env.DB.PurgeResetCheck(t.Context(), 0, 0)
	require.NoError(t, err)
	wantNext := "kata events --after " + strconv.FormatInt(resetID, 10) + " --workspace " + dir + " --agent"
	if runtime.GOOS == "windows" {
		wantNext = "& 'kata' 'events' '--after' '" + strconv.FormatInt(resetID, 10) + "' '--workspace' '" + strings.ReplaceAll(dir, "'", "''") + "' '--agent'"
	}
	assert.Equal(t, "OK events reset_required=true reset_after_id="+strconv.FormatInt(resetID, 10)+" next="+agentValue(wantNext), out)
}

func TestEvents_OneShotHumanResetRequired(t *testing.T) {
	env, dir := setupCLIEnv(t)
	short := createIssueViaHTTP(t, env, dir, "doomed")
	runCLI(t, env, dir, "purge", short, "--force", "--confirm", "PURGE kata#"+short)

	out := runCLI(t, env, dir, "events", "--after", "0")

	resetID, err := env.DB.PurgeResetCheck(t.Context(), 0, 0)
	require.NoError(t, err)
	wantNext := "kata events --after " + strconv.FormatInt(resetID, 10) + " --workspace " + dir
	if runtime.GOOS == "windows" {
		wantNext = "& 'kata' 'events' '--after' '" + strconv.FormatInt(resetID, 10) + "' '--workspace' '" + strings.ReplaceAll(dir, "'", "''") + "'"
	}
	assert.Equal(t, "reset_required: reload current state, then resume with "+wantNext, out)
}

func TestEvents_OneShotJSONResetRequiredHintAndFollowup(t *testing.T) {
	env := testenv.New(t)
	dir, _ := initLocalBoundWorkspace(t, env, "spoke-project")
	workspace := filepath.Join(t.TempDir(), "reader's workspace")
	require.NoError(t, os.Mkdir(workspace, 0o700))
	ctx := contextWithBaseURL(t.Context(), env.URL)

	doomed := createIssueViaHTTP(t, env, dir, "doomed")
	createIssueViaHTTP(t, env, dir, "survivor")
	_, stderr, err := executeRootCapture(t, ctx, "--workspace", dir, "purge", doomed, "--force", "--confirm", "PURGE spoke-project#"+doomed)
	require.NoError(t, err, stderr)
	resetID, err := env.DB.PurgeResetCheck(t.Context(), 0, 0)
	require.NoError(t, err)
	require.Positive(t, resetID)

	out, stderr, err := executeRootCapture(t, ctx, "events", "--project", "spoke-project", "--workspace", workspace, "--as", "example-agent", "--after", "0", "--limit", "50", "--json", "--quiet")
	require.NoError(t, err, stderr)
	assert.Empty(t, stderr)

	var got struct {
		KataAPIVersion int       `json:"kata_api_version"`
		ResetRequired  bool      `json:"reset_required"`
		ResetAfterID   int64     `json:"reset_after_id"`
		NextAfterID    int64     `json:"next_after_id"`
		Events         []any     `json:"events"`
		Hints          []cliHint `json:"hints"`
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
	assert.Equal(t, cliHint{
		Code:    "reset_required",
		Message: "reload current state, then resume with " + wantNext,
		Next:    wantNext,
	}, got.Hints[0])

	// Running the emitted next command advances past the purge marker and picks up new events.
	afterPurge := createIssueViaHTTP(t, env, dir, "after purge")
	followOut, followStderr, err := executeRootCapture(t, ctx, retryShellArgs(t, got.Hints[0].Next)...)
	require.NoError(t, err, followStderr)
	assert.Empty(t, followStderr)
	var follow struct {
		ResetRequired bool      `json:"reset_required"`
		Hints         []cliHint `json:"hints"`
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

func TestEvents_OneShotResetPreservesScopeFlags(t *testing.T) {
	env, dir := setupCLIEnv(t)
	short := createIssueViaHTTP(t, env, dir, "doomed")
	runCLI(t, env, dir, "purge", short, "--force", "--confirm", "PURGE kata#"+short)
	resetID, err := env.DB.PurgeResetCheck(t.Context(), 0, 0)
	require.NoError(t, err)
	resetStr := strconv.FormatInt(resetID, 10)
	ctx := contextWithBaseURL(t.Context(), env.URL)

	t.Run("all_agent", func(t *testing.T) {
		out, stderr, err := executeRootCapture(t, ctx, "events", "--all", "--after", "0", "--limit", "25", "--agent")
		require.NoError(t, err, stderr)
		assert.Empty(t, stderr)
		wantNext := "kata events --after " + resetStr + " --agent --all --limit 25"
		if runtime.GOOS == "windows" {
			wantNext = "& 'kata' 'events' '--after' '" + resetStr + "' '--agent' '--all' '--limit' '25'"
		}
		assert.Equal(t, "OK events reset_required=true reset_after_id="+resetStr+" next="+agentValue(wantNext)+"\n", out)
	})

	t.Run("project_id_json", func(t *testing.T) {
		pid := resolvePIDViaHTTP(t, env.URL, dir)
		pidStr := strconv.FormatInt(pid, 10)
		out, stderr, err := executeRootCapture(t, ctx, "events", "--project-id", pidStr, "--after", "0", "--format", "json")
		require.NoError(t, err, stderr)
		assert.Empty(t, stderr)
		var got struct {
			Hints []cliHint `json:"hints"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		require.Len(t, got.Hints, 1)
		wantNext := "kata events --after " + resetStr + " --format json --project-id " + pidStr
		if runtime.GOOS == "windows" {
			wantNext = "& 'kata' 'events' '--after' '" + resetStr + "' '--format' 'json' '--project-id' '" + pidStr + "'"
		}
		assert.Equal(t, wantNext, got.Hints[0].Next)
	})
}

func TestEvents_HelpDocumentsResetRequired(t *testing.T) {
	resetFlags(t)
	out := string(executeRoot(t, newRootCmd(), "events", "--help"))
	assert.Contains(t, out, "reset_required")
	assert.Contains(t, out, "no events")
	assert.Contains(t, out, "--after <reset_after_id>")
}

func TestEvents_OneShotAllProjectsHitsCrossProject(t *testing.T) {
	env := testenv.New(t)
	dirA := initBoundWorkspace(t, env.URL, "https://github.com/wesm/a.git")
	dirB := initBoundWorkspace(t, env.URL, "https://github.com/wesm/b.git")
	createIssueViaHTTP(t, env, dirA, "a-issue")
	createIssueViaHTTP(t, env, dirB, "b-issue")

	out := requireCmdOutput(t, env, "events", "--all", "--json")

	var b struct {
		Events []struct {
			ProjectID int64 `json:"project_id"`
		} `json:"events"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &b))
	assert.Len(t, b.Events, 4, "all-projects must include creation and issue events for both projects")
}

func TestEvents_OneShotAllProjectsAgentIncludesProject(t *testing.T) {
	env := testenv.New(t)
	dirA := initBoundWorkspace(t, env.URL, "https://github.com/wesm/a.git")
	dirB := initBoundWorkspace(t, env.URL, "https://github.com/wesm/b.git")
	createIssueViaHTTP(t, env, dirA, "a-issue")
	createIssueViaHTTP(t, env, dirB, "b-issue")

	out := requireCmdOutput(t, env, "events", "--all", "--agent")

	assert.Contains(t, out, "project=a")
	assert.Contains(t, out, "project=b")
}

func TestEvents_TailAgentEmitsOneLinePerEvent(t *testing.T) {
	env := testenv.New(t)
	dir := initBoundWorkspace(t, env.URL, "https://github.com/wesm/kata.git")

	ctx, cancel := context.WithTimeout(contextWithBaseURL(t.Context(), env.URL), 5*time.Second)
	defer cancel()
	a := startAsyncCLI(t, ctx, "--workspace", dir, "--agent", "events", "--tail", "--last-event-id=1")
	defer a.stop()

	time.Sleep(200 * time.Millisecond)
	first := createIssueViaHTTP(t, env, dir, "first")
	second := createIssueViaHTTP(t, env, dir, "second")

	out := a.awaitOutput(func(s string) bool {
		return completeAgentEventLineCount(s) >= 2
	}, 2*time.Second)

	lines := []string{}
	for l := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	require.GreaterOrEqual(t, len(lines), 2, "expected at least 2 agent event lines, got: %q", out)
	for _, l := range lines[:2] {
		assert.Regexp(t, `^OK event id=\d+ type=issue\.created issue=\S+ project=kata actor=tester$`, l)
		assert.NotContains(t, l, "{", "agent tail output must not be NDJSON")
	}
	assert.Contains(t, lines[0], "issue="+first)
	assert.Contains(t, lines[1], "issue="+second)
}

func completeAgentEventLineCount(output string) int {
	count := 0
	for _, line := range strings.SplitAfter(output, "\n") {
		if strings.HasPrefix(line, "OK event ") && strings.HasSuffix(line, "\n") {
			count++
		}
	}
	return count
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

	res, err := parseSSEStream(bufio.NewReader(strings.NewReader(input)), 0, &out, outputAgent)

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

	res, err := parseSSEStream(bufio.NewReader(strings.NewReader(input)), 0, &out, outputAgent)

	require.NoError(t, err)
	require.NotNil(t, res.Reset)
	assert.Equal(t, int64(100), res.Reset.newCursor)
	assert.Equal(t, "OK events reset_required=true reset_after_id=100\n", out.String())
}

func TestEvents_TailEmitsNDJSON(t *testing.T) {
	env := testenv.New(t)
	dir := initBoundWorkspace(t, env.URL, "https://github.com/wesm/kata.git")

	ctx, cancel := context.WithTimeout(contextWithBaseURL(t.Context(), env.URL), 5*time.Second)
	defer cancel()
	a := startAsyncCLI(t, ctx, "--workspace", dir, "events", "--tail", "--json", "--last-event-id=1")
	defer a.stop()

	time.Sleep(200 * time.Millisecond)
	createIssueViaHTTP(t, env, dir, "first")
	createIssueViaHTTP(t, env, dir, "second")

	out := a.awaitOutput(func(s string) bool {
		return strings.Count(s, "issue.created") >= 2
	}, 2*time.Second)

	lines := []string{}
	for l := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	require.GreaterOrEqual(t, len(lines), 2, "expected at least 2 NDJSON lines, got: %q", out)
	for _, l := range lines[:2] {
		var envObj map[string]any
		require.NoError(t, json.Unmarshal([]byte(l), &envObj), "each line must be a JSON object")
		assert.Equal(t, "issue.created", envObj["type"])
		assert.NotEmpty(t, envObj["project_uid"])
		assert.NotEmpty(t, envObj["issue_uid"])
	}
}

func TestEvents_NegativeAfterRejected(t *testing.T) {
	_, err := runCmdOutput(t, nil, "events", "--all", "--after=-1")
	ce := requireCLIError(t, err, ExitUsage)
	assert.Contains(t, ce.Message, "non-negative")
}

func TestEvents_NegativeLastEventIDRejected(t *testing.T) {
	_, err := runCmdOutput(t, nil, "events", "--all", "--tail", "--last-event-id=-1")
	ce := requireCLIError(t, err, ExitUsage)
	assert.Contains(t, ce.Message, "non-negative")
}

// TestEvents_TailFailsFastOn4xx pins the spec §7.2 rule: HTTP 4xx responses
// are terminal, not retryable. A bad cursor or unknown project must surface
// to the caller, not spin in the reconnect loop.
func TestEvents_TailFailsFastOn4xx(t *testing.T) {
	resetFlags(t)
	env := testenv.New(t)
	ctx, cancel := context.WithTimeout(contextWithBaseURL(t.Context(), env.URL), 5*time.Second)
	defer cancel()
	_, _, err := executeRootCapture(t, ctx, "events", "--project-id", "99999", "--tail")
	require.Error(t, err, "tail must surface 404 instead of looping")
	assert.Contains(t, err.Error(), "404")
}

func TestEvents_TailFollowsResetRequired(t *testing.T) {
	env := testenv.New(t)
	dir := initBoundWorkspace(t, env.URL, "https://github.com/wesm/kata.git")
	short := createIssueViaHTTP(t, env, dir, "doomed")

	ctx, cancel := context.WithTimeout(contextWithBaseURL(t.Context(), env.URL), 5*time.Second)
	defer cancel()
	// --json so the reset envelope is emitted as JSON for the assertion;
	// text mode would surface a reset line in a different shape.
	a := startAsyncCLI(t, ctx, "--workspace", dir, "events", "--tail", "--json")
	defer a.stop()

	time.Sleep(300 * time.Millisecond)
	pid := resolvePIDViaHTTP(t, env.URL, dir)
	project, err := env.DB.ProjectByID(t.Context(), pid)
	require.NoError(t, err)
	purgeURL := env.URL + "/api/v1/projects/" + itoa(pid) + "/issues/" + short + "/actions/purge"
	body := strings.NewReader(`{"actor":"tester"}`)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, purgeURL, body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Kata-Confirm", "PURGE "+project.Name+"#"+short)
	resp, err := env.HTTP.Do(req) //nolint:gosec // G704: test server URL, not user-controlled
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, 200, resp.StatusCode)

	out := a.awaitOutput(func(s string) bool {
		return strings.Contains(s, `"reset_required":true`)
	}, 2*time.Second)
	assert.Contains(t, out, `"reset_required":true`,
		"--tail must emit a reset envelope when the daemon sends sync.reset_required")
}

// TestEvents_TailRejectsOneShotFlags covers hammer-test finding #6:
// --tail with --limit or --after used to be silently accepted, even
// though those flags are documented as one-shot mode. --limit 1
// still streamed indefinitely. Now both reject as kindUsage.
func TestEvents_TailRejectsOneShotFlags(t *testing.T) {
	for _, args := range [][]string{
		{"events", "--tail", "--limit", "1"},
		{"events", "--tail", "--after", "5"},
	} {
		_, err := runCmdOutput(t, nil, args...)
		ce := requireCLIError(t, err, ExitUsage)
		assert.Equalf(t, kindUsage, ce.Kind, "args %v: wrong kind", args)
	}
}

// TestEvents_OneShotRejectsTailFlag mirrors the symmetric case:
// --last-event-id is documented as --tail-only, so passing it without
// --tail should reject loudly instead of being silently ignored.
func TestEvents_OneShotRejectsTailFlag(t *testing.T) {
	_, err := runCmdOutput(t, nil, "events", "--last-event-id", "5")
	_ = requireCLIError(t, err, ExitUsage)
}

// TestEvents_OneShotRejectsNonPositiveLimit: parallel to list/ready,
// --limit 0/-1 in one-shot mode rejects with kindValidation. Search
// has the same check after hammer-test #5.
func TestEvents_OneShotRejectsNonPositiveLimit(t *testing.T) {
	for _, lim := range []string{"0", "-1"} {
		_, err := runCmdOutput(t, nil, "events", "--limit", lim)
		_ = requireCLIError(t, err, ExitValidation)
	}
}

// TestEvents_PayloadShape pins the JSON wire shape: each event row carries
// issue_short_id (display) and issue_uid (canonical); the legacy
// issue_number field is gone.
func TestEvents_PayloadShape(t *testing.T) {
	f := newCLIFixture(t)
	createIssueViaHTTP(t, f.env, f.dir, "first")

	require.NoError(t, f.execute("--json", "events"))
	var got struct {
		Events []map[string]any `json:"events"`
	}
	require.NoError(t, json.Unmarshal(f.buf.Bytes(), &got))
	require.NotEmpty(t, got.Events)
	var ev map[string]any
	for _, candidate := range got.Events {
		if candidate["type"] == "issue.created" {
			ev = candidate
			break
		}
	}
	require.NotNil(t, ev)
	_, hasShort := ev["issue_short_id"]
	_, hasUID := ev["issue_uid"]
	_, hasNumber := ev["issue_number"]
	assert.True(t, hasShort, "issue_short_id missing from event row: %v", ev)
	assert.True(t, hasUID, "issue_uid missing from event row: %v", ev)
	assert.False(t, hasNumber, "issue_number still present in event row: %v", ev)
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
		require.NoError(t, printEventsHuman(cmd, wire, eventsPollOptions{}))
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
		_, err := parseSSEStream(bufio.NewReader(strings.NewReader(input)), 0, &out, outputAgent)
		require.NoError(t, err)
		assert.Equal(t, "OK event id=7 type=issue.created issue=abc4 actor=Ana\n", out.String())
	})
	t.Run("stream_json_stays_raw", func(t *testing.T) {
		input := "id: 7\nevent: issue.created\n" +
			`data: {"event_id":7,"type":"issue.created","actor":"` + actor + `"}` + "\n\n"
		var out bytes.Buffer
		_, err := parseSSEStream(bufio.NewReader(strings.NewReader(input)), 0, &out, outputJSON)
		require.NoError(t, err)
		assert.Contains(t, out.String(), actor)
	})
}

func TestEventsTailBusyKeepsReconnecting(t *testing.T) {
	t.Run("stream", func(t *testing.T) { testEventsTailBusy(t, "/api/v1/events/stream") })
	t.Run("filter version check", func(t *testing.T) { testEventsTailBusy(t, "/api/v1/health", "--type", "issue.") })
}

func testEventsTailBusy(t *testing.T, busyPath string, filters ...string) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		connected := false
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == busyPath {
				calls++
				// Exhaust the transport's three retries so the tail must reconnect.
				if calls <= 4 {
					w.Header().Set("Retry-After", "0")
					http.Error(w, "Rate exceeded.", http.StatusTooManyRequests)
					return
				}
			}
			if serveMCPTestHealth(w, r) {
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			connected = true
			<-r.Context().Done()
		}))
		previous := http.DefaultTransport
		http.DefaultTransport = server.Client().Transport
		defer func() { http.DefaultTransport = previous }()
		ctx, cancel := context.WithCancel(contextWithBaseURL(t.Context(), "http://127.0.0.1:7777"))
		done := make(chan error, 1)
		args := append([]string{"events", "--tail", "--project-id", "1"}, filters...)
		go func() { _, _, err := executeRootCapture(t, ctx, args...); done <- err }()
		// Retry-After: 0 must reach the stream before any backoff timer fires.
		synctest.Wait()
		assert.Equal(t, 5, calls)
		assert.True(t, connected)
		cancel()
		require.NoError(t, <-done)
	})
}

func TestEvents_TailLastEventIDAheadOfHeadResetsAndDeliversNewEvents(t *testing.T) {
	t.Run("agent", func(t *testing.T) {
		env := testenv.New(t)
		dir := initBoundWorkspace(t, env.URL, "https://github.com/example/kata.git")
		head, err := env.DB.MaxEventID(t.Context())
		require.NoError(t, err)
		require.Positive(t, head)

		ctx, cancel := context.WithTimeout(contextWithBaseURL(t.Context(), env.URL), 5*time.Second)
		defer cancel()
		a := startAsyncCLI(t, ctx, "--workspace", dir, "--agent", "events", "--tail", "--last-event-id", itoa(head+1000))
		defer a.stop()

		wantReset := "OK events reset_required=true reset_after_id=" + itoa(head)
		out := a.awaitOutput(func(s string) bool {
			return strings.Contains(s, wantReset+"\n")
		}, 2*time.Second)
		assert.Contains(t, out, wantReset)

		probe := createIssueViaHTTP(t, env, dir, "probe")
		out = a.awaitOutput(func(s string) bool {
			return strings.Contains(s, "issue="+probe)
		}, 2*time.Second)
		assert.NotContains(t, out, "type=project.created", "resuming from the reset cursor must skip earlier events")
		assert.Contains(t, out, "OK event id="+itoa(head+1)+" type=issue.created issue="+probe)
	})

	t.Run("json_empty_daemon", func(t *testing.T) {
		env := testenv.New(t)

		ctx, cancel := context.WithTimeout(contextWithBaseURL(t.Context(), env.URL), 5*time.Second)
		defer cancel()
		a := startAsyncCLI(t, ctx, "events", "--all", "--tail", "--json", "--last-event-id", "1000")
		defer a.stop()

		out := a.awaitOutput(func(s string) bool {
			return strings.Contains(s, `"reset_required":true,"reset_after_id":0`)
		}, 2*time.Second)
		assert.Contains(t, out, `"reset_required":true,"reset_after_id":0`)

		dir := initBoundWorkspace(t, env.URL, "https://github.com/example/kata.git")
		probe := createIssueViaHTTP(t, env, dir, "probe")
		out = a.awaitOutput(func(s string) bool {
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	resetFlags(t)
	ctx, cancel := context.WithTimeout(contextWithBaseURL(t.Context(), server.URL), 10*time.Second)
	defer cancel()
	type result struct {
		stdout string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		stdout, _, err := executeRootCapture(t, ctx, "events", "--tail", "--project-id", "1")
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	resetFlags(t)
	ctx, cancel := context.WithTimeout(contextWithBaseURL(t.Context(), server.URL), 10*time.Second)
	defer cancel()
	type result struct {
		stdout string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		stdout, _, err := executeRootCapture(t, ctx, "events", "--tail", "--project-id", "1")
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

const (
	oldEventFilterHealth  = `{"ok":true,"api_schema_version":"0.133.0"}`
	eventFilterResetFrame = "id: 7\nevent: sync.reset_required\ndata: {\"reset_after_id\":7}\n\n"
)

func TestEventsTypeFilters(t *testing.T) {
	var streams atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveMCPTestHealth(w, r) {
			return
		}
		assert.ElementsMatch(t, []string{"issue.", "project."}, r.URL.Query()["type"])
		assert.ElementsMatch(t, []string{"issue.c", "cron.run."}, r.URL.Query()["exclude_type"])
		if r.URL.Path == "/api/v1/events/stream" {
			if streams.Add(1) == 1 {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(eventFilterResetFrame))
				return
			}
			http.Error(w, "stop", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"reset_required":true,"reset_after_id":7,"next_after_id":7,"events":[]}`))
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(contextWithBaseURL(t.Context(), server.URL), 5*time.Second)
	defer cancel()
	args := []string{"events", "--type", "issue.", "--type", "project.", "--exclude-type", "issue.c", "--exclude-type", "cron.run."}
	for _, scope := range [][]string{{"--all"}, {"--project-id", "1"}} {
		out, stderr, err := executeRootCapture(t, ctx, append(args, scope...)...)
		require.NoError(t, err, stderr)
		_, command, ok := strings.Cut(out, "resume with ")
		require.True(t, ok)
		want := append([]string{"events", "--after", "7"}, scope...)
		require.Equal(t, append(want, args[1:]...), retryShellArgs(t, command))
	}
	_, _, err := executeRootCapture(t, ctx, append(args, "--all", "--tail")...)
	require.ErrorIs(t, err, errTerminalHTTP)
	require.Equal(t, int32(2), streams.Load())
}

func TestEventsPollTypeFiltersRequireSupport(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/health" {
			_, _ = w.Write([]byte(oldEventFilterHealth))
			return
		}
		assert.Equal(t, "/api/v1/events", r.URL.Path)
		assert.False(t, r.URL.Query().Has("type"))
		_, _ = w.Write([]byte(`{"events":[],"next_after_id":0}`))
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(contextWithBaseURL(t.Context(), server.URL), 5*time.Second)
	defer cancel()
	_, _, err := executeRootCapture(t, ctx, "events", "--all")
	require.NoError(t, err)
	_, _, err = executeRootCapture(t, ctx, "events", "--all", "--type", "issue.")
	require.ErrorContains(t, err, "requires daemon API")
}

func TestEventsRejectsEmptyTypePrefixesAndPositionalArgs(t *testing.T) {
	for _, flag := range []string{"--type=", "--exclude-type="} {
		_, _, err := executeRootCapture(t, t.Context(), "events", "--all", flag)
		require.ErrorContains(t, err, "nonempty")
	}
	_, _, err := executeRootCapture(t, t.Context(), "events", "--type", "issue.", "project.")
	require.ErrorContains(t, err, "project.")
}

func TestEventsFilteredHumanCursor(t *testing.T) {
	for _, tc := range []struct {
		name, body         string
		filtered, wantHint bool
	}{
		{"empty page", `{"events":[],"next_after_id":9}`, true, true},
		{"excluded suffix", `{"events":[{"event_id":8,"type":"issue.created"}],"next_after_id":9}`, true, true},
		{"visible cursor", `{"events":[{"event_id":9,"type":"issue.created"}],"next_after_id":9}`, true, false},
		{"no progress", `{"events":[],"next_after_id":7}`, true, false},
		{"unfiltered", `{"events":[],"next_after_id":9}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !serveMCPTestHealth(w, r) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(tc.body))
				}
			}))
			t.Cleanup(server.Close)
			args := []string{"events", "--all", "--after", "7"}
			if tc.filtered {
				args = append(args, "--exclude-type", "cron.run.")
			}
			out, stderr, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL), args...)
			require.NoError(t, err, stderr)
			if tc.wantHint {
				_, command, ok := strings.Cut(out, "resume with ")
				require.True(t, ok)
				require.Equal(t, []string{"events", "--after", "9", "--all", "--exclude-type", "cron.run."}, retryShellArgs(t, command))
			} else {
				require.NotContains(t, out, "--after")
			}
		})
	}
}

func TestEventsTailTypeFiltersRequireSupport(t *testing.T) {
	t.Setenv("KATA_HTTP_TIMEOUT", "")
	for _, tc := range []struct {
		name        string
		wantStreams int32
	}{
		{"initial connection", 0},
		{"reconnect", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var streams atomic.Int32
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/api/v1/health" {
						// Remote failover can take longer than the local request budget.
						time.Sleep(6 * time.Second)
						if streams.Load() < tc.wantStreams {
							serveMCPTestHealth(w, r)
						} else {
							w.Header().Set("Content-Type", "application/json")
							_, _ = w.Write([]byte(oldEventFilterHealth))
						}
						return
					}
					if streams.Add(1) > tc.wantStreams {
						http.Error(w, "unexpected stream", http.StatusForbidden)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte(eventFilterResetFrame))
				}))
				previous := httpurl.RemoteTransport
				httpurl.RemoteTransport = server.Client().Transport
				defer func() { httpurl.RemoteTransport = previous }()
				ctx, cancel := context.WithTimeout(contextWithBaseURL(t.Context(), "https://daemon.example"), 15*time.Second)
				defer cancel()
				_, _, err := executeRootCapture(t, ctx, "events", "--all", "--tail", "--exclude-type", "cron.run.")
				require.ErrorContains(t, err, "requires daemon API")
				require.Equal(t, tc.wantStreams, streams.Load())
			})
		})
	}
}
