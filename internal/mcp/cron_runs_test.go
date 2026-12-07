package mcpserver

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func cronObservation(id string, job map[string]any) map[string]any {
	return map[string]any{"uid": id, "job_uid": job["uid"], "definition_event_uid": job["definition_event_uid"], "expected_revision": 0, "status": "running", "summary": map[string]any{"version": 1, "message": "Synthetic observation"}}
}
func cronTestJob(t *testing.T, f cronFixture) map[string]any {
	t.Helper()
	return cronRecord(t, f.session, "cron_job_create", map[string]any{"uid": cronNewUID(t, f.session), "name": "Observation fixture", "definition": cronDefinition()}, "job")
}
func TestCronRunObserveReplayAndRevision(t *testing.T) {
	f := newCronFixture(t)
	job := cronTestJob(t, f)
	id := cronNewUID(t, f.session)
	args := cronObservation(id, job)
	first := cronOK(t, f.session, "cron_run_observe", args)
	require.Equal(t, false, first["replayed"])
	require.Equal(t, float64(1), first["run"].(map[string]any)["revision"])
	replay := cronOK(t, f.session, "cron_run_observe", args)
	require.Equal(t, true, replay["replayed"])
	require.Equal(t, first["run"], replay["run"])
	args["status"] = "succeeded"
	require.True(t, cronCall(t, f.session, "cron_run_observe", args).IsError)
	args["expected_revision"] = 1
	updated := cronOK(t, f.session, "cron_run_observe", args)
	require.Equal(t, false, updated["replayed"])
	require.Equal(t, float64(2), updated["run"].(map[string]any)["revision"])
	shown := cronRecord(t, f.session, "cron_run", map[string]any{"uid": id}, "run")
	require.Equal(t, updated["run"], shown)
	require.Equal(t, "succeeded", shown["status"])
	delete(args, "expected_revision")
	require.True(t, cronCall(t, f.session, "cron_run_observe", args).IsError)
}
func TestCronRunDistinctSameOccurrence(t *testing.T) {
	f := newCronFixture(t)
	job := cronRecord(t, f.session, "cron_job_create", map[string]any{"uid": cronNewUID(t, f.session), "name": "Fixture", "definition": cronDefinition()}, "job")
	for range 2 {
		args := cronObservation(cronNewUID(t, f.session), job)
		args["job_uid"] = job["uid"]
		args["definition_event_uid"] = job["definition_event_uid"]
		args["occurrence_key"] = "synthetic-occurrence"
		cronOK(t, f.session, "cron_run_observe", args)
	}
	runs := cronOK(t, f.session, "cron_runs", map[string]any{"job_uid": job["uid"]})["runs"].([]any)
	require.Len(t, runs, 2)
	value := runs[0].(map[string]any)
	require.Equal(t, "default", value["staleness"].(map[string]any)["basis"])
	shown := cronRecord(t, f.session, "cron_run", map[string]any{"uid": value["uid"]}, "run")
	require.Equal(t, value["staleness"], shown["staleness"])
	require.NotEqual(t, runs[0].(map[string]any)["uid"], runs[1].(map[string]any)["uid"])
}
func TestCronRunTeammateAttribution(t *testing.T) {
	f := newCronFixture(t)
	job := cronTestJob(t, f)
	issue, _, err := f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Title: "Attribution fixture", Author: "example-agent"})
	require.NoError(t, err)
	for _, test := range []struct {
		input *string
		want  any
	}{{nil, "default-worker"}, {new("worker-b"), "worker-b"}, {new(""), nil}} {
		args := cronObservation(cronNewUID(t, f.session), job)
		args["issue_uid"] = issue.UID
		if test.input != nil {
			args["teammate"] = *test.input
		}
		result := cronRecord(t, f.session, "cron_run_observe", args, "run")
		require.Equal(t, "example-agent", result["actor"])
		require.Equal(t, test.want, result["teammate"])
	}
	after, err := f.store.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Equal(t, issue.Revision, after.Revision)
	require.Equal(t, issue.Owner, after.Owner)
	require.Equal(t, issue.Status, after.Status)
	bad := cronObservation(cronNewUID(t, f.session), job)
	bad["teammate"] = "invalid/handle"
	require.True(t, cronCall(t, f.session, "cron_run_observe", bad).IsError)
	bad = cronObservation(cronNewUID(t, f.session), job)
	bad["actor"] = "override"
	require.True(t, cronCall(t, f.session, "cron_run_observe", bad).IsError)
}
func TestCronRunPagination(t *testing.T) {
	f := newCronFixture(t)
	job := cronTestJob(t, f)
	var ids []string
	for range 3 {
		id := cronNewUID(t, f.session)
		ids = append(ids, id)
		cronOK(t, f.session, "cron_run_observe", cronObservation(id, job))
	}
	first := cronOK(t, f.session, "cron_runs", map[string]any{"limit": 2})
	require.Len(t, first["runs"], 2)
	require.Equal(t, ids[1], first["next_before_uid"])
	second := cronOK(t, f.session, "cron_runs", map[string]any{"limit": 2, "before_uid": first["next_before_uid"]})
	require.Len(t, second["runs"], 1)
	require.Equal(t, ids[0], second["runs"].([]any)[0].(map[string]any)["uid"])
	require.Empty(t, second["next_before_uid"])
	for _, limit := range []int{-1, 0, 101} {
		require.True(t, cronCall(t, f.session, "cron_runs", map[string]any{"limit": limit}).IsError)
	}
}
func TestCronRunExactNumbersAndTimes(t *testing.T) {
	f := newCronFixture(t)
	job := cronTestJob(t, f)
	args := cronObservation(cronNewUID(t, f.session), job)
	args["summary"] = map[string]any{"version": 1, "input_tokens": json.Number("9007199254740993")}
	args["started_at"] = "2026-10-18T12:00:00Z"
	args["ended_at"] = "2026-10-18T12:01:00Z"
	args["status"] = "succeeded"
	result := cronCall(t, f.session, "cron_run_observe", args)
	require.False(t, result.IsError, "%s", mustJSON(t, result))
	require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, "9007199254740993")
	shown, err := f.store.CronRun(t.Context(), f.project.ID, args["uid"].(string))
	require.NoError(t, err)
	require.Equal(t, int64(9007199254740993), shown.Summary.InputTokens)
	require.Equal(t, time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC), *shown.StartedAt)
}

func TestCronRunProjectSelectionAndInvalidEvidence(t *testing.T) {
	f := newCronFixture(t)
	session := connectTestServerWithOptions(t, Options{Client: f.client, Scope: NewAllScope(), Actor: "example-agent", Version: "test"})
	for _, name := range []string{"cron_capabilities", "cron_workflows"} {
		require.True(t, cronCall(t, session, name, map[string]any{}).IsError, "%s cannot silently select a project", name)
		cronOK(t, session, name, map[string]any{"project": f.project.Name})
	}
	// Job and run lists read across the startup scope when project is omitted.
	for _, name := range []string{"cron_jobs", "cron_runs"} {
		cronOK(t, session, name, map[string]any{})
		cronOK(t, session, name, map[string]any{"project": f.project.Name})
	}
	job := cronTestJob(t, f)
	for _, change := range []map[string]any{
		{"expected_revision": -1},
		{"status": "completed"},
		{"summary": map[string]any{"version": 2}},
		{"summary": map[string]any{"version": 1, "input_tokens": -1}},
		{"summary": map[string]any{"version": 1, "steps": []any{map[string]any{"key": "review", "status": "failed", "message": "before\x00after"}}}},
		{"job_uid": "invalid"},
		{"definition_event_uid": "01ARZ3NDEKTSV4RRFFQ69G5FAV"},
	} {
		args := cronObservation(cronNewUID(t, f.session), job)
		maps.Copy(args, change)
		require.True(t, cronCall(t, f.session, "cron_run_observe", args).IsError)
	}
	require.Empty(t, cronOK(t, f.session, "cron_runs", map[string]any{})["runs"])
}

func TestCronRunsStatusFilter(t *testing.T) {
	f := newCronFixture(t)
	ended := time.Now().UTC().Format(time.RFC3339Nano)
	job := cronTestJob(t, f)
	skippedID := cronNewUID(t, f.session)
	skip := cronObservation(skippedID, job)
	skip["status"], skip["ended_at"] = "skipped", ended
	cronOK(t, f.session, "cron_run_observe", skip)
	cronOK(t, f.session, "cron_run_observe", cronObservation(cronNewUID(t, f.session), job))
	runs := cronOK(t, f.session, "cron_runs", map[string]any{"status": []string{"skipped"}})["runs"].([]any)
	require.Len(t, runs, 1)
	require.Equal(t, skippedID, runs[0].(map[string]any)["uid"])
	require.Len(t, cronOK(t, f.session, "cron_runs", map[string]any{})["runs"].([]any), 2)
	require.Len(t, cronOK(t, f.session, "cron_runs", map[string]any{"status": []string{"skipped", "running"}})["runs"].([]any), 2)
	require.Len(t, cronOK(t, f.session, "cron_runs", map[string]any{"status": []string{"running", "failed"}, "job_uid": job["uid"], "before_uid": skippedID})["runs"].([]any), 0)
	require.True(t, cronCall(t, f.session, "cron_runs", map[string]any{"status": []string{"skipped", "bogus"}}).IsError)
}

func TestCronRunsStatusFilterRequiresNewerDaemon(t *testing.T) {
	var runCalls atomic.Int32
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			writeJSON(w, map[string]any{"ok": true, "api_schema_version": "0.91.0"})
		case "/api/v1/projects":
			writeJSON(w, map[string]any{"projects": []any{projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "example-project")}})
		default:
			runCalls.Add(1)
			http.NotFound(w, r)
		}
	})
	scope, err := NewAllowlistScope([]ProjectIdentity{{ID: 1, UID: "01HAAAAAAAAAAAAAAAAAAAAAAA", Name: "example-project"}})
	require.NoError(t, err)
	h := toolHandlers{options: Options{Client: client, Scope: scope, Actor: "worker"}}
	_, _, err = h.cronRuns(t.Context(), nil, CronRunsInput{Status: []string{"skipped", "failed"}})
	require.ErrorContains(t, err, "requires daemon API 0.92.0 or newer")
	require.Zero(t, runCalls.Load())
}

func TestCronRunStats(t *testing.T) {
	f := newCronFixture(t)
	result := cronOK(t, f.session, "cron_run_stats", map[string]any{"bucket": "day", "until": "2026-11-01T00:00:00Z"})
	require.Equal(t, []any{}, result["buckets"])
	require.Contains(t, result, "success_rate")
	require.Nil(t, result["success_rate"])
	require.Contains(t, result, "duration_seconds")
	require.Nil(t, result["duration_seconds"])
	require.Equal(t, "2026-11-01T00:00:00Z", result["window"].(map[string]any)["until"])
	relative := cronOK(t, f.session, "cron_run_stats", map[string]any{"since": "2d", "until": "2026-11-01T00:00:00Z"})
	require.Equal(t, "2026-10-30T00:00:00Z", relative["window"].(map[string]any)["since"])
	badUID := cronCall(t, f.session, "cron_run_stats", map[string]any{"job_uid": "invalid"})
	require.True(t, badUID.IsError)
	require.Contains(t, badUID.Content[0].(*sdkmcp.TextContent).Text, "cron UID must be a full ULID")
	failure := cronCall(t, f.session, "cron_run_stats", map[string]any{"bucket": "week"})
	require.True(t, failure.IsError)
	require.Contains(t, failure.Content[0].(*sdkmcp.TextContent).Text, "invalid bucket")
	require.NotContains(t, failure.Content[0].(*sdkmcp.TextContent).Text, `"error":`)
	require.True(t, cronCall(t, f.session, "cron_run_stats", map[string]any{"job_uid": "01J00000000000000000000010", "workflow_uid": "01J00000000000000000000020"}).IsError)
	job := cronTestJob(t, f)
	args := cronObservation(cronNewUID(t, f.session), job)
	args["status"] = "succeeded"
	args["started_at"] = "2026-10-18T12:00:00Z"
	args["ended_at"] = "2026-10-18T12:01:00Z"
	cronOK(t, f.session, "cron_run_observe", args)
	result = cronOK(t, f.session, "cron_run_stats", map[string]any{"job_uid": job["uid"], "bucket": "day", "until": "2026-11-01T00:00:00Z"})
	require.Equal(t, float64(1), result["scanned"])
	require.Equal(t, float64(1), result["success_rate"])
	require.Len(t, result["buckets"], 1)
	require.Equal(t, float64(60), result["duration_seconds"].(map[string]any)["median"])
	result = cronOK(t, f.session, "cron_run_stats", map[string]any{"job_uid": "01J00000000000000000000010", "until": "2026-11-01T00:00:00Z"})
	require.Equal(t, float64(0), result["scanned"])
	require.NotContains(t, result, "buckets")
}

func TestCronRunStatsRequiresAPIVersion(t *testing.T) {
	var calls atomic.Int32
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			writeJSON(w, map[string]any{"api_schema_version": "0.88.0"})
			return
		}
		calls.Add(1)
		http.NotFound(w, r)
	})
	h := toolHandlers{options: Options{Client: client}}
	_, _, err := h.cronRunStats(t.Context(), nil, CronRunStatsInput{})
	require.ErrorContains(t, err, "upgrade the daemon")
	require.Zero(t, calls.Load())
}

func TestCronRunSessionsPassThrough(t *testing.T) {
	f := newCronFixture(t)
	job := cronTestJob(t, f)
	id := cronNewUID(t, f.session)
	args := cronObservation(id, job)
	args["summary"] = map[string]any{"version": 1, "sessions": []map[string]string{{"agent": "codex", "session_id": "00000000-0000-4000-8000-000000000001", "step": "main"}}, "sessions_incomplete": true}
	recorded := cronRecord(t, f.session, "cron_run_observe", args, "run")
	shown := cronRecord(t, f.session, "cron_run", map[string]any{"uid": id}, "run")
	require.Equal(t, recorded["summary"], shown["summary"])
	wantSummary := map[string]any{
		"version": float64(1),
		"sessions": []any{
			map[string]any{
				"agent":      "codex",
				"session_id": "00000000-0000-4000-8000-000000000001",
				"step":       "main",
			},
		},
		"sessions_incomplete": true,
	}
	require.Equal(t, wantSummary, shown["summary"])
	listed := cronOK(t, f.session, "cron_runs", map[string]any{"limit": 10})
	runs := listed["runs"].([]any)
	require.Len(t, runs, 1)
	require.Equal(t, wantSummary, runs[0].(map[string]any)["summary"])
}

func TestCronRunObserveSessionsRequiresAPIVersion(t *testing.T) {
	var observeCalls atomic.Int32
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			writeJSON(w, map[string]any{"api_schema_version": "0.96.0"})
			return
		}
		observeCalls.Add(1)
		http.NotFound(w, r)
	})
	h := toolHandlers{options: Options{Client: client, ProjectID: 1, ProjectName: "spoke-project", Actor: "worker"}}
	incomplete := true
	_, _, err := h.cronRunObserve(t.Context(), nil, CronRunObserveInput{
		UID:     "01ARZ3NDEKTSV4RRFFQ69G5FAV",
		Status:  generated.ObserveCronRunBodyStatus("running"),
		Summary: cron.Summary{Version: 1, SessionsIncomplete: &incomplete},
	})
	require.ErrorContains(t, err, "upgrade the daemon")
	require.Zero(t, observeCalls.Load())
}

func TestCronRunObserveStructuredSummaryRequiresAPIVersion(t *testing.T) {
	var observeCalls atomic.Int32
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			writeJSON(w, map[string]any{"api_schema_version": "0.101.0"})
			return
		}
		observeCalls.Add(1)
		http.NotFound(w, r)
	})
	h := toolHandlers{options: Options{Client: client, ProjectID: 1, ProjectName: "spoke-project", Actor: "worker"}}
	_, _, err := h.cronRunObserve(t.Context(), nil, CronRunObserveInput{
		UID:     "01ARZ3NDEKTSV4RRFFQ69G5FAV",
		Status:  generated.ObserveCronRunBodyStatus("failed"),
		Summary: cron.Summary{Version: 1, Reason: "agent_quota"},
	})
	require.ErrorContains(t, err, "upgrade the daemon")
	require.Zero(t, observeCalls.Load())
}

// The advertised tool carries the input schema and must explain both the
// skipped-run contract and that a later summary replaces all evidence.
func TestCronRunObserveSessionInputSchema(t *testing.T) {
	listed, err := connectRawTestServerWithOptions(t, Options{Client: inertTestClient(t), ProjectID: 42, ProjectName: "spoke-project", Actor: "example-agent", Version: "test", StartupSections: []string{"cron"}}).ListTools(t.Context(), nil)
	require.NoError(t, err)
	advertised := false
	for _, tool := range listed.Tools {
		if tool.Name == "kata_cron_run_observe" {
			advertised = true
			help := strings.ToLower(tool.Description)
			require.Contains(t, help, "needs no issue_uid or started_at")
			require.Contains(t, help, "reason: <code>")
			require.Contains(t, help, "replac")
			require.Contains(t, help, "omit")
			require.Contains(t, help, "clear")
		}
	}
	require.True(t, advertised, "cron run observation tool was not advertised")

	schema, err := inputSchemaFor[CronRunObserveInput]("kata.cron_run_observe").Resolve(nil)
	require.NoError(t, err)

	session := map[string]any{"agent": "codex", "session_id": "00000000-0000-4000-8000-000000000001"}
	nullStep := maps.Clone(session)
	nullStep["step"] = nil
	emptyStep := maps.Clone(session)
	emptyStep["step"] = ""
	tooLongStep := maps.Clone(session)
	tooLongStep["step"] = strings.Repeat("a", 257)
	sixtyFour := make([]any, 64)
	for i := range sixtyFour {
		sixtyFour[i] = map[string]any{"agent": "codex", "session_id": fmt.Sprintf("00000000-0000-4000-8000-%012d", i)}
	}
	// One accepted control: the maximum count, a step and the incomplete marker together.
	sixtyFour[0].(map[string]any)["step"] = "main"
	tooMany := append(append([]any{}, sixtyFour...), map[string]any{"agent": "codex", "session_id": "00000000-0000-4000-8000-000000000064"})
	for _, tc := range []struct {
		name    string
		summary map[string]any
		valid   bool
	}{
		{"omitted", map[string]any{"version": 1}, true},
		{"bounded sessions, step and marker", map[string]any{"version": 1, "sessions": sixtyFour, "sessions_incomplete": true}, true},
		{"null sessions", map[string]any{"version": 1, "sessions": nil}, false},
		{"empty sessions", map[string]any{"version": 1, "sessions": []any{}}, false},
		{"too many sessions", map[string]any{"version": 1, "sessions": tooMany}, false},
		{"null step", map[string]any{"version": 1, "sessions": []any{nullStep}}, false},
		{"empty step", map[string]any{"version": 1, "sessions": []any{emptyStep}}, false},
		{"too long step", map[string]any{"version": 1, "sessions": []any{tooLongStep}}, false},
		{"false incomplete", map[string]any{"version": 1, "sessions_incomplete": false}, false},
		{"null incomplete", map[string]any{"version": 1, "sessions_incomplete": nil}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := map[string]any{"uid": "01ARZ3NDEKTSV4RRFFQ69G5FAV", "expected_revision": 0, "status": "running", "summary": tc.summary}
			err := schema.Validate(input)
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestCronRunSummaryRoundTrip(t *testing.T) {
	f := newCronFixture(t)
	job := cronTestJob(t, f)
	for _, summary := range []map[string]any{
		{"version": float64(1), "steps": []any{}},
		{"version": float64(1), "trigger": "request"},
		{"version": float64(1), "reason": "agent_quota", "usage": map[string]any{"model": "model-large", "cost_micros": float64(0), "currency": "USD"}, "steps": []any{map[string]any{"key": "review", "status": "failed", "exit_code": float64(0), "started_at": "2026-11-03T01:00:00-08:00"}}, "log_ref": "urn:example:run"},
	} {
		args := cronObservation(cronNewUID(t, f.session), job)
		args["summary"] = summary
		first := cronOK(t, f.session, "cron_run_observe", args)
		require.Equal(t, summary, first["run"].(map[string]any)["summary"])
		again := cronOK(t, f.session, "cron_run_observe", args)
		require.Equal(t, true, again["replayed"])
		require.Equal(t, first["run"], again["run"])
	}
}

func TestCronRunSummaryRejectsNullMembers(t *testing.T) {
	f := newCronFixture(t)
	job := cronTestJob(t, f)
	for _, member := range []string{"reason", "usage", "steps", "log_ref", "trigger"} {
		t.Run(member, func(t *testing.T) {
			id := cronNewUID(t, f.session)
			args := cronObservation(id, job)
			args["summary"] = map[string]any{"version": 1, member: nil}
			result := cronCall(t, f.session, "cron_run_observe", args)
			require.True(t, result.IsError, "%s", mustJSON(t, result))
			_, err := f.store.CronRun(t.Context(), f.project.ID, id)
			require.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}

func TestCronRunReasonFilter(t *testing.T) {
	f := newCronFixture(t)
	job := cronTestJob(t, f)
	wanted := cronNewUID(t, f.session)
	for _, id := range []string{wanted, cronNewUID(t, f.session)} {
		args := cronObservation(id, job)
		reason := "timeout"
		if id == wanted {
			reason = "failed"
		}
		args["summary"] = map[string]any{"version": 1, "reason": reason}
		cronOK(t, f.session, "cron_run_observe", args)
	}
	runs := cronOK(t, f.session, "cron_runs", map[string]any{"reason": "failed", "limit": 1})["runs"].([]any)
	require.Len(t, runs, 1)
	require.Equal(t, wanted, runs[0].(map[string]any)["uid"])
	result := cronCall(t, f.session, "cron_runs", map[string]any{"reason": "INVALID"})
	require.True(t, result.IsError)
	require.Contains(t, string(mustJSON(t, result)), "invalid reason code")
}

func TestMCPCronRunsReasonRefusesOldDaemon(t *testing.T) {
	var version atomic.Value
	version.Store(`{"ok":true,"api_schema_version":"0.102.0"}`)
	var reads, probes atomic.Int32
	var wantReason atomic.Value
	wantReason.Store("failed")
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/health" {
			probes.Add(1)
			_, _ = w.Write([]byte(version.Load().(string)))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/cron/runs") {
			reads.Add(1)
			assert.Equal(t, wantReason.Load().(string), r.URL.Query().Get("reason"))
			_, _ = w.Write([]byte(`{"runs":[]}`))
			return
		}
		_, _ = w.Write(daemonResponse(r))
	}))
	defer daemon.Close()
	client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
	require.NoError(t, err)
	session := connectTestServerWithClient(t, client)
	// Reuse the session across upgrades and downgrades: no cached permission.
	for _, health := range []string{`{"ok":true,"api_schema_version":"0.102.0"}`, `{"ok":true,"api_schema_version":"0.101.0"}`, `{"ok":true,"api_schema_version":""}`, `{"ok":true}`, `{"ok":true,"api_schema_version":"0.102.0"}`} {
		version.Store(health)
		before := reads.Load()
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_cron_runs", Arguments: map[string]any{"reason": "failed"}})
		require.NoError(t, err)
		if strings.Contains(health, "0.102.0") {
			require.False(t, result.IsError, "%s", mustJSON(t, result))
			require.Equal(t, before+1, reads.Load())
		} else {
			require.True(t, result.IsError)
			require.Contains(t, string(mustJSON(t, result)), "requires daemon API 0.102.0 or newer")
			require.Equal(t, before, reads.Load())
		}
	}
	require.EqualValues(t, 5, probes.Load())
	// An unfiltered read remains usable without a version handshake.
	version.Store(`{"ok":true,"api_schema_version":"0.101.0"}`)
	wantReason.Store("")
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_cron_runs", Arguments: map[string]any{}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", mustJSON(t, result))
	require.EqualValues(t, 5, probes.Load())
	require.EqualValues(t, 3, reads.Load())
}

// Contract: observe input keeps rejecting explicit null summary members, but
// applies no raw size limit; the daemon bounds the re-encoded summary.
func TestCronRunObserveInputDecodesEscapedSummary(t *testing.T) {
	message := strings.Repeat(`\u4e2d`, 11000)
	var in CronRunObserveInput
	require.NoError(t, json.Unmarshal([]byte(`{"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV","status":"running","summary":{"version":1,"message":"`+message+`"}}`), &in))
	require.Equal(t, strings.Repeat("中", 11000), in.Summary.Message)
	err := json.Unmarshal([]byte(`{"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV","status":"running","summary":{"version":1,"reason":null}}`), &in)
	require.ErrorIs(t, err, cron.ErrInvalid)
}
