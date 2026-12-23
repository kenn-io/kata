package issuecmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

type recurrenceRow struct {
	recurrenceView
	TemplateTitle    string   `json:"template_title"`
	TemplateBody     string   `json:"template_body"`
	TemplateOwner    *string  `json:"template_owner"`
	TemplatePriority *int64   `json:"template_priority"`
	TemplateLabels   []string `json:"template_labels"`
}

func listRecurrencesViaHTTP(t *testing.T, env *testenv.Env, pid int64) []recurrenceRow {
	t.Helper()
	body := clitest.GetJSON[struct {
		Recurrences []recurrenceRow `json:"recurrences"`
	}](t, env.URL+"/api/v1/projects/"+clitest.Itoa(pid)+"/recurrences")
	return body.Recurrences
}

// isolateCallerZone points both caller-zone sources at nothing so a test sees
// only the zone it sets itself, whatever the machine running it is set to.
func isolateCallerZone(t *testing.T) {
	t.Helper()
	t.Setenv("TZ", "")
	require.NoError(t, os.Unsetenv("TZ"))
	prev := cli.LocaltimePath
	cli.LocaltimePath = filepath.Join(t.TempDir(), "no-localtime")
	t.Cleanup(func() { cli.LocaltimePath = prev })
}

// interceptingProxy forwards to the daemon unless intercept answers the
// request itself and returns true.
func interceptingProxy(t *testing.T, env *testenv.Env, intercept func(http.ResponseWriter, *http.Request) bool) string {
	t.Helper()
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	// Rewrite, unlike the default director, adds no X-Forwarded-For header,
	// which the daemon would read as a remote caller.
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
	srv := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !intercept(w, r) {
			proxy.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestScheduleRepeatStartsRecurrenceFromTheIssue(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	created := clitest.PostJSON[struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}](t, env.URL+"/api/v1/projects/"+clitest.Itoa(pid)+"/issues", map[string]any{
		"actor": "tester", "title": "Water the plants", "body": "front room first",
		"owner": "alice", "priority": 2, "labels": []string{"home"},
	})
	ref := created.Issue.ShortID

	out := realdaemon.RunCLI(t, env, dir, "schedule", ref, "2026-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "Europe/Paris")
	assert.Contains(t, out, "scheduled_on: 2026-11-02")
	assert.Contains(t, out, "timezone: Europe/Paris")

	recs := listRecurrencesViaHTTP(t, env, pid)
	require.Len(t, recs, 1)
	assert.Equal(t, "FREQ=WEEKLY", recs[0].RRule)
	assert.Equal(t, "2026-11-02", recs[0].DTStart)
	assert.Equal(t, "Europe/Paris", recs[0].Timezone)
	assert.Equal(t, "Water the plants", recs[0].TemplateTitle)
	assert.Equal(t, "front room first", recs[0].TemplateBody)
	require.NotNil(t, recs[0].TemplatePriority)
	assert.EqualValues(t, 2, *recs[0].TemplatePriority)
	assert.Equal(t, []string{"home"}, recs[0].TemplateLabels)
	assert.Nil(t, recs[0].TemplateOwner, "the owner must not carry to later occurrences")

	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"scheduled_on":"2026-11-02","timezone":"Europe/Paris"}`, string(issue.Issue.Metadata))
}

const (
	fakeSeriesUID       = "01HZNQ7VFPK1XGD8R5MSER1ES1"
	fakeRecurrencesPath = fakeProjectPath + "/recurrences"
)

// repeatState is an issue and the rule that it follows, as the daemon shows
// them at one time. No rule means that the issue does not repeat.
type repeatState struct {
	issue  db.Issue
	labels []string
	series *db.Recurrence
}

func repeatIssue(metadata string) db.Issue {
	issue := fakeIssue("aaa1", "Weekly review").Issue
	issue.Metadata = db.JSONBlob(metadata)
	return issue
}

// repeating is the issue as the latest task of a series.
func repeating(metadata, rule, start, zone, next string) repeatState {
	state := repeatState{issue: repeatIssue(metadata), series: &db.Recurrence{
		ID: 4, UID: fakeSeriesUID, ProjectID: fakeProjectID, RRule: rule, DTStart: start, Timezone: zone, Revision: 3,
	}}
	state.issue.RecurrenceID = new(int64(4))
	state.series.LastMaterializedUID = &state.issue.UID
	if next != "" {
		state.series.NextOccurrenceKey = &next
	}
	return state
}

const parisMetadata = `{"scheduled_on":"2026-11-02","timezone":"Europe/Paris"}`

func weeklyInParis() repeatState {
	return repeating(parisMetadata, "FREQ=WEEKLY", "2026-11-02", "Europe/Paris", "2026-11-09")
}

// respondRepeat makes the daemon show before until the first write to a
// recurrence, and after from then on. A write answers with refusal, if there is
// one. The fake daemon then stands for one that somebody else changed first.
func respondRepeat(d *clitest.FakeDaemon, before, after repeatState, refusal *api.ErrorEnvelope) {
	var written atomic.Bool
	current := func() repeatState {
		if written.Load() {
			return after
		}
		return before
	}
	d.Handle("GET /api/v1/projects/{project}/issues/{ref}", func(w http.ResponseWriter, _ *http.Request) {
		state := current()
		body := api.ShowIssueResponseBody{Issue: api.ShowIssueOut{Issue: state.issue, Labels: state.labels}, CloseEvidence: []api.RetainedEvidence{}}
		for _, label := range state.labels {
			body.Labels = append(body.Labels, db.IssueLabel{Label: label})
		}
		clitest.WriteJSON(w, http.StatusOK, body)
	})
	d.Handle("GET /api/v1/projects/{project}/recurrences", func(w http.ResponseWriter, _ *http.Request) {
		var list api.ListRecurrencesResponse
		list.Body.Recurrences = []db.Recurrence{}
		if series := current().series; series != nil {
			list.Body.Recurrences = append(list.Body.Recurrences, *series)
		}
		clitest.WriteJSON(w, http.StatusOK, list.Body)
	})
	write := func(status int, response any) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			written.Store(true)
			if refusal != nil {
				clitest.WriteJSON(w, refusal.Status, refusal)
				return
			}
			if response == nil {
				w.WriteHeader(status)
				return
			}
			clitest.WriteJSON(w, status, response)
		}
	}
	var series db.Recurrence
	if after.series != nil {
		series = *after.series
	}
	var created api.CreateRecurrenceResponse
	created.Body.Recurrence = series
	var patched api.PatchRecurrenceResponse
	patched.Body.Recurrence, patched.Body.Changed = series, true
	d.Handle("POST /api/v1/projects/{project}/recurrences", write(http.StatusCreated, created.Body))
	d.Handle("PATCH /api/v1/projects/{project}/recurrences/{uid}", write(http.StatusOK, patched.Body))
	d.Handle("DELETE /api/v1/projects/{project}/recurrences/{uid}", write(http.StatusNoContent, nil))
}

func newRepeatDaemon(t *testing.T, before, after repeatState) *clitest.FakeDaemon {
	t.Helper()
	isolateCallerZone(t)
	d := newBoundFakeDaemon(t)
	respondRepeat(d, before, after, nil)
	return d
}

func requireNoRecurrenceWrites(t *testing.T, d *clitest.FakeDaemon) {
	t.Helper()
	assert.Empty(t, d.Requests(http.MethodPost, fakeRecurrencesPath))
	assert.Empty(t, d.Requests(http.MethodPatch, fakeRecurrencesPath+"/"+fakeSeriesUID))
	assert.Empty(t, d.Requests(http.MethodDelete, fakeRecurrencesPath+"/"+fakeSeriesUID))
}

func startedZone(t *testing.T, d *clitest.FakeDaemon) string {
	t.Helper()
	var body api.CreateRecurrenceRequest
	d.Request(http.MethodPost, fakeRecurrencesPath).Decode(t, &body.Body)
	return body.Body.Timezone
}

// Later tasks copy the issue, but not its owner. The priority travels as a
// field, so a priority label would say it twice.
func TestScheduleRepeatStartSendsTheIssueAsTemplate(t *testing.T) {
	before := repeatState{issue: repeatIssue(`{}`), labels: []string{"p2", "routine"}}
	before.issue.Body, before.issue.Priority, before.issue.Owner = "front room first", new(int64(2)), new("worker")
	d := newRepeatDaemon(t, before, weeklyInParis())
	assert.Equal(t, "aaa1 repeat started\nscheduled_on: 2026-11-02\ntimezone: Europe/Paris\n"+
		"repeat: FREQ=WEEKLY, start 2026-11-02, timezone Europe/Paris, next 2026-11-09 once the latest task is done\n",
		d.Output("--as", "worker", "schedule", "aaa1", "2026-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "Europe/Paris"))
	request := d.Request(http.MethodPost, fakeRecurrencesPath)
	assert.JSONEq(t, `{"actor":"worker","initial_issue_ref":"aaa1","rrule":"FREQ=WEEKLY","dtstart":"2026-11-02","timezone":"Europe/Paris",
		"template":{"title":"Weekly review","body":"front room first","priority":2,"labels":["routine"]}}`, string(request.Body))
	assert.Empty(t, request.Header.Get("If-Match"))
}

// A daemon older than API 0.24.0 returns labels only in the top-level labels
// array of a show response, not under issue.labels.
func TestScheduleRepeatKeepsLabelsFromAnOlderShowResponse(t *testing.T) {
	isolateCallerZone(t)
	d := newBoundFakeDaemon(t)
	d.Handle("GET "+fakeIssuesPath+"/aaa1", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"issue":{"project_id":7,"uid":"01HZNQ7VFPK1XGD8R5MABCaaa1","short_id":"aaa1","title":"Water the plants","status":"open","metadata":{},"revision":1},"comments":[],"links":[],"labels":[{"label":"home"}]}`))
	})
	d.RespondStatus("POST "+fakeRecurrencesPath, http.StatusCreated, api.CreateRecurrenceResponse{})
	d.Output("schedule", "aaa1", "2026-11-02", "--repeat", "FREQ=DAILY", "--timezone", "UTC")
	var body api.CreateRecurrenceRequest
	d.Request(http.MethodPost, fakeRecurrencesPath).Decode(t, &body.Body)
	assert.Equal(t, []string{"home"}, body.Body.Template.Labels)
}

func TestScheduleRepeatZoneSources(t *testing.T) {
	const inChicago = `{"timezone":"America/Chicago"}`
	for _, tc := range []struct {
		name, metadata, daemonZone, tz, localtime string
		args                                      []string
		want                                      string
	}{
		{name: "flag wins over everything", metadata: inChicago, daemonZone: "Europe/Berlin", tz: "Asia/Tokyo", args: []string{"--timezone", "Europe/Paris"}, want: "Europe/Paris"},
		{name: "issue metadata wins over the daemon and caller", metadata: inChicago, daemonZone: "Europe/Berlin", tz: "Asia/Tokyo", want: "America/Chicago"},
		{name: "daemon default wins over the caller", daemonZone: "Europe/Paris", tz: "Asia/Tokyo", want: "Europe/Paris"},
		{name: "TZ environment", tz: ":Asia/Tokyo", localtime: "/usr/share/zoneinfo/Australia/Sydney", want: "Asia/Tokyo"},
		{name: "localtime link", localtime: "/usr/share/zoneinfo/Australia/Sydney", want: "Australia/Sydney"},
		{name: "nothing", want: "UTC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateCallerZone(t)
			if tc.tz != "" {
				t.Setenv("TZ", tc.tz)
			}
			if tc.localtime != "" {
				cli.LocaltimePath = filepath.Join(t.TempDir(), "localtime")
				require.NoError(t, os.Symlink(tc.localtime, cli.LocaltimePath))
			}
			if tc.metadata == "" {
				tc.metadata = `{}`
			}
			d := newBoundFakeDaemon(t, func(h *api.HealthResponse) { h.Body.DefaultTimezone = tc.daemonZone })
			respondRepeat(d, repeatState{issue: repeatIssue(tc.metadata)}, weeklyInParis(), nil)
			d.Output(append([]string{"schedule", "aaa1", "2026-11-02", "--repeat", "FREQ=DAILY"}, tc.args...)...)
			assert.Equal(t, tc.want, startedZone(t, d))
		})
	}
}

// "Local" is the zone of whichever host reads it.
func TestScheduleRepeatNeverSendsLocal(t *testing.T) {
	d := newRepeatDaemon(t, repeatState{issue: repeatIssue(`{}`)}, weeklyInParis())
	_, _, err := d.Run("schedule", "aaa1", "2026-11-02", "--repeat", "FREQ=DAILY", "--timezone", "Local")
	assert.Equal(t, `"Local" is not an IANA zone; pass --timezone with a name like Europe/Paris`, clitest.RequireCLIError(t, err, cli.ExitValidation).Message)
	requireNoRecurrenceWrites(t, d)
}

func dailyInTokyo() repeatState {
	return repeating(parisMetadata, "FREQ=DAILY", "2026-11-09", "Asia/Tokyo", "2026-11-10")
}

// A change moves the series and not the task that is already there, and the
// output must say so.
func TestScheduleRepeatChangesAnExistingRecurrence(t *testing.T) {
	d := newRepeatDaemon(t, weeklyInParis(), dailyInTokyo())
	assert.Equal(t, "aaa1 repeat changed\n"+
		"repeat: FREQ=DAILY, start 2026-11-09, timezone Asia/Tokyo, next 2026-11-10 once the latest task is done\n"+
		"scheduled_on: 2026-11-02 (this issue's date did not move)\n"+
		"timezone: Europe/Paris (this issue's zone did not change)\n",
		d.Output("--as", "worker", "schedule", "aaa1", "2026-11-09", "--repeat", "FREQ=DAILY", "--timezone", "Asia/Tokyo"))
	request := d.Request(http.MethodPatch, fakeRecurrencesPath+"/"+fakeSeriesUID)
	assert.JSONEq(t, `{"actor":"worker","rrule":"FREQ=DAILY","dtstart":"2026-11-09","timezone":"Asia/Tokyo"}`, string(request.Body))
	assert.Equal(t, `"rev-3"`, request.Header.Get("If-Match"))
	assert.Empty(t, d.Requests(http.MethodPost, fakeRecurrencesPath), "a change must not start a second recurrence")

	// The issue still says Paris. The zone of the series is the newer one.
	d = newRepeatDaemon(t, dailyInTokyo(), dailyInTokyo())
	d.Output("schedule", "aaa1", "2026-11-16", "--repeat", "FREQ=WEEKLY")
	var body api.PatchRecurrenceRequest
	d.Request(http.MethodPatch, fakeRecurrencesPath+"/"+fakeSeriesUID).Decode(t, &body.Body)
	assert.Equal(t, new("Asia/Tokyo"), body.Body.Timezone)
}

func TestScheduleRepeatStopEndsTheRecurrence(t *testing.T) {
	d := newRepeatDaemon(t, weeklyInParis(), repeatState{issue: weeklyInParis().issue})
	assert.Equal(t, "aaa1 repeat stopped\nscheduled_on: 2026-11-02\ntimezone: Europe/Paris\n", d.Output("--as", "worker", "schedule", "aaa1", "--repeat", "-"))
	request := d.Request(http.MethodDelete, fakeRecurrencesPath+"/"+fakeSeriesUID)
	assert.Equal(t, url.Values{"actor": {"worker"}}, request.Query)
	assert.Equal(t, `"rev-3"`, request.Header.Get("If-Match"))
}

func TestScheduleRepeatStopWithoutAnActiveRecurrenceWritesNothing(t *testing.T) {
	stopped := repeatState{issue: weeklyInParis().issue} // The issue keeps the id of a stopped series.
	for name, state := range map[string]repeatState{"stopped before": stopped, "never repeated": {issue: repeatIssue(`{}`)}} {
		t.Run(name, func(t *testing.T) {
			d := newRepeatDaemon(t, state, state)
			_, _, err := d.Run("schedule", "aaa1", "--repeat", "-")
			ce := clitest.RequireCLIError(t, err, cli.ExitNotFound)
			assert.Equal(t, cli.KindNotFound, ce.Kind)
			assert.Equal(t, "issue has no active recurrence; nothing was written", ce.Message)
			requireNoRecurrenceWrites(t, d)
		})
	}
}

// The error shows the rule that won, so that the caller can decide again.
func TestScheduleRepeatLosingARaceReportsTheCurrentRule(t *testing.T) {
	const lost = "revision conflict: the recurrence changed since it was read; nothing was written"
	monthly := repeating(parisMetadata, "FREQ=MONTHLY", "2026-11-02", "Europe/Paris", "2026-12-02")
	monthly.series.Revision = 5
	for _, tc := range []struct {
		name  string
		args  []string
		after repeatState
		want  string
	}{
		{"change", []string{"2026-11-09", "--repeat", "FREQ=DAILY"}, monthly, lost + " (it now repeats FREQ=MONTHLY from 2026-11-02 in Europe/Paris, rev-5)"},
		{"stop", []string{"--repeat", "-"}, monthly, lost + " (it now repeats FREQ=MONTHLY from 2026-11-02 in Europe/Paris, rev-5)"},
		{"stopped meanwhile", []string{"2026-11-09", "--repeat", "FREQ=DAILY"}, repeatState{issue: monthly.issue}, lost + " (the recurrence was stopped meanwhile)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateCallerZone(t)
			d := newBoundFakeDaemon(t)
			respondRepeat(d, weeklyInParis(), tc.after, &api.ErrorEnvelope{Status: http.StatusPreconditionFailed, Error: api.ErrorBody{Code: "revision_conflict", Message: "stale"}})
			_, _, err := d.Run(append([]string{"schedule", "aaa1"}, tc.args...)...)
			ce := clitest.RequireCLIError(t, err, cli.ExitConfirm)
			assert.Equal(t, cli.KindConfirm, ce.Kind)
			assert.Equal(t, tc.want, ce.Message)
		})
	}
}

func TestScheduleRepeatPrintsTheDaemonsRejectionOfARule(t *testing.T) {
	isolateCallerZone(t)
	d := newBoundFakeDaemon(t)
	before := repeatState{issue: repeatIssue(`{}`)}
	const message = `invalid rrule "every other tuesday"`
	respondRepeat(d, before, before, &api.ErrorEnvelope{Status: http.StatusBadRequest, Error: api.ErrorBody{Code: "validation", Message: message}})
	_, _, err := d.Run("schedule", "aaa1", "2026-11-02", "--repeat", "every other tuesday", "--timezone", "UTC")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Equal(t, cli.KindValidation, ce.Kind)
	assert.Equal(t, message, ce.Message)
	var body api.CreateRecurrenceRequest
	d.Request(http.MethodPost, fakeRecurrencesPath).Decode(t, &body.Body)
	assert.Equal(t, "every other tuesday", body.Body.RRule, "only the daemon judges a rule")
}

func TestScheduleRepeatRefusesTheParentOfACronJob(t *testing.T) {
	parent := repeatState{issue: repeatIssue(`{"cron.progress.01ARZ3NDEKTSV4RRFFQ69G5FAV":{}}`)}
	for _, args := range [][]string{{"2026-11-02", "--repeat", "FREQ=DAILY", "--timezone", "UTC"}, {"--repeat", "-"}} {
		d := newRepeatDaemon(t, parent, parent)
		_, _, err := d.Run(append([]string{"schedule", "aaa1"}, args...)...)
		ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
		assert.Equal(t, cli.KindValidation, ce.Kind)
		assert.Contains(t, ce.Hint, "kata cron job create --parent")
		requireNoRecurrenceWrites(t, d)
	}
}

func TestScheduleRepeatHonorsIfMatch(t *testing.T) {
	plain := repeatState{issue: repeatIssue(`{}`)}
	start := []string{"2026-11-02", "--repeat", "FREQ=DAILY", "--timezone", "UTC"}
	for name, tc := range map[string]struct {
		before repeatState
		args   []string
	}{"start": {plain, start}, "stop": {weeklyInParis(), []string{"--repeat", "-"}}} {
		t.Run("stale "+name, func(t *testing.T) {
			d := newRepeatDaemon(t, tc.before, tc.before)
			_, _, err := d.Run(append([]string{"schedule", "--if-match", "rev-99", "aaa1"}, tc.args...)...)
			ce := clitest.RequireCLIError(t, err, cli.ExitConfirm)
			assert.Equal(t, cli.KindConfirm, ce.Kind)
			assert.Equal(t, "revision conflict: issue revision is 1, not rev-99; nothing was written", ce.Message)
			requireNoRecurrenceWrites(t, d)
		})
	}

	// The issue can still change after the command read it, so the daemon gets
	// the revision too.
	for _, refusal := range []*api.ErrorEnvelope{nil, {Status: http.StatusPreconditionFailed, Error: api.ErrorBody{Code: "revision_conflict", Message: "stale"}}} {
		t.Run(fmt.Sprintf("daemon refuses %t", refusal != nil), func(t *testing.T) {
			isolateCallerZone(t)
			d := newBoundFakeDaemon(t)
			respondRepeat(d, plain, weeklyInParis(), refusal)
			_, _, err := d.Run(append([]string{"schedule", "--if-match", "1", "aaa1"}, start...)...)
			assert.Equal(t, `"rev-1"`, d.Request(http.MethodPost, fakeRecurrencesPath).Header.Get("If-Match"))
			if refusal == nil {
				require.NoError(t, err)
				return
			}
			assert.Equal(t, "revision conflict: the issue changed since it was read; nothing was written", clitest.RequireCLIError(t, err, cli.ExitConfirm).Message)
		})
	}
}

// An older daemon does not check the revision when a recurrence starts. It has
// always checked the one of the recurrence, which guards a change.
func TestScheduleRepeatIfMatchOnAnOlderDaemonOnlyBlocksStarting(t *testing.T) {
	isolateCallerZone(t)
	d := newBoundFakeDaemon(t, withAPIVersion("0.36.0"))
	respondRepeat(d, repeatState{issue: repeatIssue(`{}`)}, weeklyInParis(), nil)
	_, _, err := d.Run("schedule", "--if-match", "1", "aaa1", "2026-11-02", "--repeat", "FREQ=DAILY", "--timezone", "UTC")
	require.ErrorContains(t, err, "--if-match when starting a recurrence requires daemon API 0.37.0")
	requireNoRecurrenceWrites(t, d)

	d = newBoundFakeDaemon(t, withAPIVersion("0.36.0"))
	respondRepeat(d, weeklyInParis(), dailyInTokyo(), nil)
	d.Output("schedule", "--if-match", "1", "aaa1", "2026-11-09", "--repeat", "FREQ=DAILY")
	d.Request(http.MethodPatch, fakeRecurrencesPath+"/"+fakeSeriesUID)
}

func TestScheduleRepeatUsageErrors(t *testing.T) {
	for _, args := range [][]string{
		{"--repeat", "FREQ=DAILY", "--timezone", "UTC"},
		{"2026-11-02", "--repeat", "-"},
		{"--repeat", "-", "--timezone", "UTC"},
		{"2026-11-02", "--timezone", "UTC"},
		{},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			_, _, err := clitest.NewFakeDaemon(t).Run(append([]string{"schedule", "aaa1"}, args...)...)
			_ = clitest.RequireCLIError(t, err, cli.ExitUsage)
		})
	}
}

func TestScheduleRepeatStructuredOutput(t *testing.T) {
	stopped := repeatState{issue: weeklyInParis().issue}
	recurrence := func(rule, start, zone, next string) string {
		return `,"recurrence":{"id":4,"uid":"` + fakeSeriesUID + `","rrule":"` + rule + `","dtstart":"` + start + `","timezone":"` + zone + `","next_occurrence_key":"` + next + `","revision":3}`
	}
	for _, tc := range []struct {
		action        string
		before, after repeatState
		args          []string
		agent, json   string
	}{
		{"started", repeatState{issue: repeatIssue(`{}`)}, weeklyInParis(), []string{"2026-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "Europe/Paris"},
			" rrule=FREQ=WEEKLY start=2026-11-02 recurrence_timezone=Europe/Paris", recurrence("FREQ=WEEKLY", "2026-11-02", "Europe/Paris", "2026-11-09")},
		{"changed", weeklyInParis(), dailyInTokyo(), []string{"2026-11-09", "--repeat", "FREQ=DAILY", "--timezone", "Asia/Tokyo"},
			" rrule=FREQ=DAILY start=2026-11-09 recurrence_timezone=Asia/Tokyo", recurrence("FREQ=DAILY", "2026-11-09", "Asia/Tokyo", "2026-11-10")},
		{"stopped", weeklyInParis(), stopped, []string{"--repeat", "-"}, "", ""},
	} {
		t.Run(tc.action, func(t *testing.T) {
			run := func(mode string) string {
				return newRepeatDaemon(t, tc.before, tc.after).Output(append([]string{mode, "schedule", "aaa1"}, tc.args...)...)
			}
			assert.Equal(t, "OK schedule ref=aaa1 repeat="+tc.action+" scheduled_on=2026-11-02 timezone=Europe/Paris"+tc.agent+"\n", run("--agent"))
			assert.JSONEq(t, `{"kata_api_version":1,"ref":"aaa1","action":"`+tc.action+`","scheduled_on":"2026-11-02","timezone":"Europe/Paris"`+tc.json+`}`, run("--json"))
		})
	}
}

func TestShowPrintsTheRecurrenceAndJSONCarriesIt(t *testing.T) {
	d := newRepeatDaemon(t, weeklyInParis(), weeklyInParis())
	assert.Contains(t, d.Output("show", "aaa1"), "repeat: FREQ=WEEKLY, start 2026-11-02, timezone Europe/Paris, next 2026-11-09 once the latest task is done\n")
	var body struct {
		Recurrence jsontext.Value `json:"recurrence"`
	}
	require.NoError(t, json.Unmarshal([]byte(d.Output("--json", "show", "aaa1")), &body))
	assert.JSONEq(t, `{"id":4,"uid":"`+fakeSeriesUID+`","rrule":"FREQ=WEEKLY","dtstart":"2026-11-02","timezone":"Europe/Paris","next_occurrence_key":"2026-11-09","revision":3}`, string(body.Recurrence))

	plain := repeatState{issue: repeatIssue(`{}`)}
	d = newRepeatDaemon(t, plain, plain)
	assert.NotContains(t, d.Output("show", "aaa1"), "repeat:")
	assert.NotContains(t, d.Output("--json", "show", "aaa1"), `"recurrence"`)
}

// An old reference finds an issue that moved to another project. Its series
// belongs to the project where the issue is now.
func TestScheduleRepeatThroughAMovedIssuesOldRefUsesItsCurrentProject(t *testing.T) {
	const movedRecurrences = "/api/v1/projects/8/recurrences"
	moved := func(state repeatState) repeatState {
		state.issue.ProjectID, state.issue.ShortID = 8, "bbb2"
		return state
	}
	for _, tc := range []struct {
		action, method, path string
		before, after        repeatState
		args                 []string
	}{
		{"started", http.MethodPost, movedRecurrences, repeatState{issue: repeatIssue(`{}`)}, weeklyInParis(), []string{"2026-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "UTC"}},
		{"changed", http.MethodPatch, movedRecurrences + "/" + fakeSeriesUID, weeklyInParis(), dailyInTokyo(), []string{"2026-11-09", "--repeat", "FREQ=DAILY"}},
		{"stopped", http.MethodDelete, movedRecurrences + "/" + fakeSeriesUID, weeklyInParis(), repeatState{issue: weeklyInParis().issue}, []string{"--repeat", "-"}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			d := newRepeatDaemon(t, moved(tc.before), moved(tc.after))
			var project api.ShowProjectResponse
			project.Body.Project = api.ProjectOut{ID: 8, Name: "target-project"}
			d.Respond("GET /api/v1/projects/8", project)
			out := d.Output(append([]string{"schedule", "example-project#aaa1"}, tc.args...)...)
			assert.Equal(t, "target-project#bbb2 repeat "+tc.action, strings.Split(out, "\n")[0])
			request := d.Request(tc.method, tc.path)
			if tc.method == http.MethodPost {
				var body api.CreateRecurrenceRequest
				request.Decode(t, &body.Body)
				assert.Equal(t, "bbb2", body.Body.InitialIssueRef)
			}
			assert.Empty(t, d.Requests(http.MethodGet, fakeRecurrencesPath), "the old project has no such recurrence")
			if tc.action != "stopped" {
				assert.Contains(t, d.Output("show", "example-project#aaa1"), "repeat: "+tc.after.series.RRule)
			}
		})
	}
}

// Only a close as done creates the next task. After any other close the
// commands must not promise a date that will not come.
func TestStoppedSeries(t *testing.T) {
	const metadata = `{"scheduled_on":"2027-01-04","timezone":"UTC"}`
	closedAs := func(state repeatState, reason string) repeatState {
		state.issue.Status, state.issue.ClosedReason = "closed", &reason
		return state
	}
	weekly := repeating(metadata, "FREQ=WEEKLY", "2027-01-04", "UTC", "2027-01-11")
	exhausted := repeating(metadata, "FREQ=WEEKLY;COUNT=1", "2027-01-04", "UTC", "")
	ended := repeatState{issue: weekly.issue}
	for _, tc := range []struct {
		name  string
		state repeatState
		hint  bool
	}{{"wontfix", weekly, true}, {"ended", ended, false}, {"exhausted", exhausted, false}} {
		t.Run("close "+tc.name, func(t *testing.T) {
			closed := closedAs(tc.state, "wontfix")
			d := newRepeatDaemon(t, closed, closed)
			var response api.MutationResponse
			response.Body.Issue, response.Body.Event, response.Body.Changed = closed.issue, fakeEvent(closed.issue), true
			response.Body.ParentReady = &api.IssueRef{ShortID: "ccc3", QualifiedID: "example-project#ccc3", Title: "Reports", Status: "open"}
			d.Respond("POST "+fakeIssuesPath+"/aaa1/actions/close", response)
			var got struct {
				Hints []cli.Hint `json:"hints"`
			}
			out := d.Output("--json", "close", "aaa1", "--wontfix", "-m", "Skipping this week because the office is closed for the holiday.")
			require.NoError(t, json.Unmarshal([]byte(out), &got))
			if !tc.hint {
				require.Len(t, got.Hints, 1)
				assert.Equal(t, "parent_ready", got.Hints[0].Code)
				return
			}
			require.Len(t, got.Hints, 2)
			assert.Equal(t, "parent_ready", got.Hints[0].Code)
			assert.Equal(t, "recurrence_stopped", got.Hints[1].Code)
			reopen := "kata reopen --json -- aaa1"
			if runtime.GOOS == "windows" {
				reopen = "& 'kata' 'reopen' '--json' '--' 'aaa1'"
			}
			assert.Equal(t, "no next task was created for 2027-01-11, because only closing as done continues the series. To resume it, run `"+reopen+
				"`, then close the task with --done and evidence (such as --commit, --pr, or --reviewed) when the work is finished", got.Hints[1].Message)
		})
	}

	for _, tc := range []struct {
		name  string
		state repeatState
		text  string
		next  any
	}{
		{"closed as wontfix", closedAs(weekly, "wontfix"), "stopped: closed as wontfix; reopen this task and close it as done to resume", nil},
		{"open again", weekly, "next 2027-01-11 once the latest task is done", "2027-01-11"},
	} {
		t.Run("read "+tc.name, func(t *testing.T) {
			d := newRepeatDaemon(t, tc.state, tc.state)
			for _, args := range [][]string{{"show", "aaa1"}, {"schedule", "aaa1", "2027-01-04", "--repeat", "FREQ=WEEKLY", "--timezone", "UTC"}} {
				assert.Contains(t, d.Output(args...), "repeat: FREQ=WEEKLY, start 2027-01-04, timezone UTC, "+tc.text+"\n")
				var body struct {
					Recurrence map[string]any `json:"recurrence"`
				}
				require.NoError(t, json.Unmarshal([]byte(d.Output(append([]string{"--json"}, args...)...)), &body))
				require.Contains(t, body.Recurrence, "next_occurrence_key")
				assert.Equal(t, tc.next, body.Recurrence["next_occurrence_key"])
			}
		})
	}
}

func TestShowNamesTheRestoreWhenTheLatestTaskWasDeleted(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	// A bare ref would resolve in the current folder's project, not the series'.
	other := clitest.InitBoundWorkspace(t, env.URL, "https://github.com/wesm/other.git")
	first := realdaemon.CreateIssue(t, env, pid, "Weekly review")
	realdaemon.RunCLI(t, env, dir, "schedule", first, "2027-01-04", "--repeat", "FREQ=WEEKLY", "--timezone", "UTC")
	closeDone := func(ref string) {
		t.Helper()
		realdaemon.RunCLI(t, env, dir, "close", ref, "--done", "-m", "Finished this week's review and recorded the outcome.", "--reviewed", "docs/weekly-review.md")
	}
	latest := func() string {
		t.Helper()
		recs, err := env.DB.ListRecurrencesByProject(t.Context(), pid)
		require.NoError(t, err)
		require.Len(t, recs, 1)
		issue, err := env.DB.IssueByUID(t.Context(), *recs[0].LastMaterializedUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		return issue.ShortID
	}
	nextDate := func() any {
		t.Helper()
		var body struct {
			Recurrence map[string]any `json:"recurrence"`
		}
		require.NoError(t, json.Unmarshal([]byte(realdaemon.RunCLI(t, env, other, "--json", "show", "kata#"+first)), &body))
		require.Contains(t, body.Recurrence, "next_occurrence_key")
		return body.Recurrence["next_occurrence_key"]
	}
	closeDone(first)
	second := latest()
	require.NotEqual(t, first, second)
	assert.Equal(t, "2027-01-18", nextDate())

	realdaemon.RunCLI(t, env, dir, "delete", second, "--force", "--confirm", "DELETE kata#"+second)
	for _, mode := range []string{"--format=human", "--agent"} {
		show := realdaemon.RunCLI(t, env, other, mode, "show", "kata#"+first)
		assert.Contains(t, show, "stopped: the latest task was deleted")
		assert.Regexp(t, "restore[^`]*kata#"+second+"'?`", show)
		assert.NotContains(t, show, "next 2027-01-18")
	}
	assert.Nil(t, nextDate())

	realdaemon.RunCLI(t, env, other, "restore", "kata#"+second)
	assert.Equal(t, "2027-01-18", nextDate())
	closeDone(second)
	third := latest()
	require.NotEqual(t, second, third, "the restored task continues the series")

	realdaemon.RunCLI(t, env, dir, "purge", third, "--force", "--confirm", "PURGE kata#"+third)
	assert.NotContains(t, realdaemon.RunCLI(t, env, dir, "show", first), "kata restore", "a purged task cannot be restored")
}
