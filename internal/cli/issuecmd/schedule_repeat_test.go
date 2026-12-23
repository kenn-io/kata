package issuecmd

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/daemon/httpd"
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

func TestScheduleRepeatPriorityLabelRecovery(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	priority := int64(2)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Review", Author: "tester", Priority: &priority, Labels: []string{"p2", "routine"}})
	require.NoError(t, err)
	clitest.RunCLI(t, env, dir, "schedule", issue.ShortID, "2026-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "UTC")
	recs := listRecurrencesViaHTTP(t, env, pid)
	require.Len(t, recs, 1)
	assert.Equal(t, []string{"routine"}, recs[0].TemplateLabels)
	require.NotNil(t, recs[0].TemplatePriority)
	assert.Equal(t, priority, *recs[0].TemplatePriority)
	labels, err := env.DB.LabelsForIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"p2", "routine"}, labels)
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

func TestScheduleRepeatStartsRecurrenceFromTheIssue(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	created := clitest.PostJSON[struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}](t, env.URL+"/api/v1/projects/"+clitest.Itoa(pid)+"/issues", map[string]any{
		"actor": "tester", "title": "Water the plants", "body": "front room first",
		"owner": "alice", "priority": 2, "labels": []string{"home"},
	})
	ref := created.Issue.ShortID

	out := clitest.RunCLI(t, env, dir, "schedule", ref, "2026-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "Europe/Paris")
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

// A daemon older than API 0.24.0 returns labels only in the top-level labels
// array of a show response, not under issue.labels.
func TestScheduleRepeatKeepsLabelsFromAnOlderShowResponse(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	created := clitest.PostJSON[struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}](t, env.URL+"/api/v1/projects/"+clitest.Itoa(pid)+"/issues", map[string]any{
		"actor": "tester", "title": "Water the plants", "labels": []string{"home"},
	})
	ref := created.Issue.ShortID
	showPath := "/api/v1/projects/" + clitest.Itoa(pid) + "/issues/" + ref
	older := interceptingProxy(t, env, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || r.URL.Path != showPath {
			return false
		}
		var shown map[string]jsontext.Value
		require.NoError(t, json.Unmarshal(clitest.GetJSON[jsontext.Value](t, env.URL+r.URL.RequestURI()), &shown))
		var issue map[string]jsontext.Value
		require.NoError(t, json.Unmarshal(shown["issue"], &issue))
		delete(issue, "labels")
		encoded, err := json.Marshal(issue)
		require.NoError(t, err)
		shown["issue"] = encoded
		body, err := json.Marshal(shown)
		require.NoError(t, err)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
		return true
	})

	_, stderr, err := runCLIAgainst(t, older, dir, "schedule", ref, "2026-11-02", "--repeat", "FREQ=DAILY", "--timezone", "UTC")
	require.NoError(t, err, stderr)

	recs := listRecurrencesViaHTTP(t, env, pid)
	require.Len(t, recs, 1)
	assert.Equal(t, []string{"home"}, recs[0].TemplateLabels)
}

func TestScheduleRepeatZoneSources(t *testing.T) {
	cases := []struct {
		name       string
		setup      func(t *testing.T, env *testenv.Env, dir, ref string)
		args       []string
		want       string
		daemonZone string
	}{
		{
			name: "flag wins over everything",
			setup: func(t *testing.T, env *testenv.Env, dir, ref string) {
				setIssueTimezoneMeta(t, env, dir, ref, "America/Chicago")
				t.Setenv("TZ", "Asia/Tokyo")
			},
			args: []string{"--timezone", "Europe/Paris"},
			want: "Europe/Paris",
		},
		{
			name: "issue metadata wins over the caller zone",
			setup: func(t *testing.T, env *testenv.Env, dir, ref string) {
				setIssueTimezoneMeta(t, env, dir, ref, "America/Chicago")
				t.Setenv("TZ", "Asia/Tokyo")
			},
			want: "America/Chicago",
		},
		{
			name:       "daemon default",
			daemonZone: "Europe/Paris",
			want:       "Europe/Paris",
		},
		{
			name:  "TZ environment",
			setup: func(t *testing.T, _ *testenv.Env, _, _ string) { t.Setenv("TZ", ":Asia/Tokyo") },
			want:  "Asia/Tokyo",
		},
		{
			name: "localtime link",
			setup: func(t *testing.T, _ *testenv.Env, _, _ string) {
				link := filepath.Join(t.TempDir(), "localtime")
				require.NoError(t, os.Symlink("/usr/share/zoneinfo/Australia/Sydney", link))
				cli.LocaltimePath = link
			},
			want: "Australia/Sydney",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateCallerZone(t)
			env, dir, pid := clitest.SetupCLIWorkspaceOptions(t, func(cfg *httpd.Config) { cfg.DefaultTimezone = tc.daemonZone })
			ref := clitest.CreateIssue(t, env, pid, "zone source")
			if tc.setup != nil {
				tc.setup(t, env, dir, ref)
			}

			args := append([]string{"schedule", ref, "2026-11-02", "--repeat", "FREQ=DAILY"}, tc.args...)
			clitest.RunCLI(t, env, dir, args...)

			recs := listRecurrencesViaHTTP(t, env, pid)
			require.Len(t, recs, 1)
			assert.Equal(t, tc.want, recs[0].Timezone)
		})
	}
}

func setIssueTimezoneMeta(t *testing.T, env *testenv.Env, dir, ref, zone string) {
	t.Helper()
	clitest.RunCLI(t, env, dir, "meta", "set", ref, "timezone", zone)
}

func TestScheduleRepeatJSONOutput(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "json output")

	started := clitest.RunCLI(t, env, dir, "--json", "schedule", ref, "2026-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "Europe/Paris")
	var start map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(started), &start))
	assert.JSONEq(t, `"started"`, string(start["action"]))
	assert.JSONEq(t, `"2026-11-02"`, string(start["scheduled_on"]))
	assert.JSONEq(t, `"Europe/Paris"`, string(start["timezone"]))
	var startedRec recurrenceView
	require.NoError(t, json.Unmarshal(start["recurrence"], &startedRec))
	assert.Equal(t, "FREQ=WEEKLY", startedRec.RRule)

	changed := clitest.RunCLI(t, env, dir, "--json", "schedule", ref, "2026-11-09", "--repeat", "FREQ=DAILY", "--timezone", "Asia/Tokyo")
	var change map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(changed), &change))
	assert.JSONEq(t, `"changed"`, string(change["action"]))
	assert.JSONEq(t, `"2026-11-02"`, string(change["scheduled_on"]))
	assert.JSONEq(t, `"Europe/Paris"`, string(change["timezone"]), "the issue's own zone is reported on a change too")
	var changedRec recurrenceView
	require.NoError(t, json.Unmarshal(change["recurrence"], &changedRec))
	assert.Equal(t, "FREQ=DAILY", changedRec.RRule)
	assert.Equal(t, "2026-11-09", changedRec.DTStart)
	assert.Equal(t, "Asia/Tokyo", changedRec.Timezone)
}

func TestScheduleRepeatNeverSendsLocal(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "local zone")
	_, _, err := clitest.RunCLIWithErr(t, env, dir, "schedule", ref, "2026-11-02", "--repeat", "FREQ=DAILY", "--timezone", "Local")
	_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Empty(t, listRecurrencesViaHTTP(t, env, pid))
}

func TestScheduleRepeatChangesAnExistingRecurrence(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "changing")
	clitest.RunCLI(t, env, dir, "schedule", ref, "2026-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "Europe/Paris")
	before := listRecurrencesViaHTTP(t, env, pid)
	require.Len(t, before, 1)

	out := clitest.RunCLI(t, env, dir, "schedule", ref, "2026-11-09", "--repeat", "FREQ=DAILY", "--timezone", "Asia/Tokyo")
	assert.Contains(t, out, "repeat: FREQ=DAILY, start 2026-11-09, timezone Asia/Tokyo")
	assert.Contains(t, out, "scheduled_on: 2026-11-02 (this issue's date did not move)")
	assert.Contains(t, out, "timezone: Europe/Paris (this issue's zone did not change)")

	after := listRecurrencesViaHTTP(t, env, pid)
	require.Len(t, after, 1, "a change must not start a second recurrence")
	assert.Equal(t, before[0].UID, after[0].UID)
	assert.Equal(t, "FREQ=DAILY", after[0].RRule)
	assert.Equal(t, "2026-11-09", after[0].DTStart)
	assert.Equal(t, "Asia/Tokyo", after[0].Timezone)
	assert.Greater(t, after[0].Revision, before[0].Revision)

	// The issue's own timezone metadata is still Paris; a later change that
	// names no zone keeps the recurrence's zone, not the stale one.
	clitest.RunCLI(t, env, dir, "schedule", ref, "2026-11-16", "--repeat", "FREQ=WEEKLY")
	again := listRecurrencesViaHTTP(t, env, pid)
	require.Len(t, again, 1)
	assert.Equal(t, "FREQ=WEEKLY", again[0].RRule)
	assert.Equal(t, "Asia/Tokyo", again[0].Timezone)
}

// movingProxy forwards to the daemon, but the first PATCH to a recurrence is
// preceded by a competing change, so the revision the CLI read is stale.
func movingProxy(t *testing.T, env *testenv.Env, competing func()) string {
	t.Helper()
	return proxyBefore(t, env, func(r *http.Request) bool {
		return (r.Method == http.MethodPatch || r.Method == http.MethodDelete) && strings.Contains(r.URL.Path, "/recurrences/")
	}, competing)
}

// proxyBefore forwards to the daemon, running competing once before the first
// request that match accepts.
func proxyBefore(t *testing.T, env *testenv.Env, match func(*http.Request) bool, competing func()) string {
	t.Helper()
	var once sync.Once
	return interceptingProxy(t, env, func(_ http.ResponseWriter, r *http.Request) bool {
		if match(r) {
			once.Do(competing)
		}
		return false
	})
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !intercept(w, r) {
			proxy.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func runCLIAgainst(t *testing.T, baseURL, dir string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), baseURL), append([]string{"--workspace", dir}, args...)...)
}

func patchRecurrenceViaHTTP(t *testing.T, env *testenv.Env, pid int64, rec recurrenceRow, rule string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"actor": "tester", "rrule": rule})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch,
		env.URL+"/api/v1/projects/"+clitest.Itoa(pid)+"/recurrences/"+rec.UID, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("If-Match", `"rev-`+clitest.Itoa(rec.Revision)+`"`)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestScheduleRepeatChangeLosingTheRaceWritesNothingAndReportsTheCurrentRule(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "contended")
	clitest.RunCLI(t, env, dir, "schedule", ref, "2026-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "UTC")
	rec := listRecurrencesViaHTTP(t, env, pid)[0]

	base := movingProxy(t, env, func() { patchRecurrenceViaHTTP(t, env, pid, rec, "FREQ=MONTHLY") })
	_, stderr, err := runCLIAgainst(t, base, dir, "schedule", ref, "2026-11-09", "--repeat", "FREQ=DAILY")
	ce := clitest.RequireCLIError(t, err, cli.ExitConfirm)
	assert.Equal(t, cli.KindConfirm, ce.Kind)
	assert.Contains(t, stderr, "revision conflict")
	assert.Contains(t, stderr, "FREQ=MONTHLY")

	after := listRecurrencesViaHTTP(t, env, pid)
	require.Len(t, after, 1)
	assert.Equal(t, "FREQ=MONTHLY", after[0].RRule, "the losing change must not overwrite the winner")
	assert.Equal(t, "2026-11-02", after[0].DTStart)
}

func TestScheduleRepeatStopEndsTheRecurrenceAndKeepsTheIssue(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "stopping")
	clitest.RunCLI(t, env, dir, "schedule", ref, "2026-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "UTC")

	out := clitest.RunCLI(t, env, dir, "schedule", ref, "--repeat", "-")
	assert.Contains(t, out, "stopped")
	assert.Empty(t, listRecurrencesViaHTTP(t, env, pid))
	assert.Contains(t, clitest.RunCLI(t, env, dir, "show", ref), "[open]")
}

func TestScheduleRepeatStopWhenAlreadyStoppedWritesNothing(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "stopped twice")
	clitest.RunCLI(t, env, dir, "schedule", ref, "2026-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "UTC")
	clitest.RunCLI(t, env, dir, "schedule", ref, "--repeat", "-")

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir, "schedule", ref, "--repeat", "-")
	ce := clitest.RequireCLIError(t, err, cli.ExitNotFound)
	assert.Equal(t, cli.KindNotFound, ce.Kind)
	assert.Contains(t, stderr, "no active recurrence")

	plain := clitest.CreateIssue(t, env, pid, "never repeated")
	_, stderr, err = clitest.RunCLIWithErr(t, env, dir, "schedule", plain, "--repeat", "-")
	_ = clitest.RequireCLIError(t, err, cli.ExitNotFound)
	assert.Contains(t, stderr, "no active recurrence")
}

func TestScheduleRepeatStopLosingTheRaceWritesNothing(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "contended stop")
	clitest.RunCLI(t, env, dir, "schedule", ref, "2026-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "UTC")
	rec := listRecurrencesViaHTTP(t, env, pid)[0]

	base := movingProxy(t, env, func() { patchRecurrenceViaHTTP(t, env, pid, rec, "FREQ=MONTHLY") })
	_, stderr, err := runCLIAgainst(t, base, dir, "schedule", ref, "--repeat", "-")
	_ = clitest.RequireCLIError(t, err, cli.ExitConfirm)
	assert.Contains(t, stderr, "FREQ=MONTHLY")
	require.Len(t, listRecurrencesViaHTTP(t, env, pid), 1)
}

func TestScheduleRepeatPrintsTheDaemonsRejectionOfARule(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "bad rule")

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir, "schedule", ref, "2026-11-02", "--repeat", "every other tuesday", "--timezone", "UTC")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Equal(t, cli.KindValidation, ce.Kind)
	assert.Contains(t, stderr, "every other tuesday", "the daemon's message, which quotes the rule, is printed as is")
	assert.Empty(t, listRecurrencesViaHTTP(t, env, pid))
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{}`, string(issue.Issue.Metadata))
}

func TestScheduleRepeatRefusesTheParentOfACronJob(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "cron parent")
	_, err := env.DB.ExecContext(t.Context(),
		`UPDATE issues SET metadata='{"cron.progress.01ARZ3NDEKTSV4RRFFQ69G5FAV":{}}' WHERE short_id=?`, ref)
	require.NoError(t, err)

	for _, args := range [][]string{
		{"schedule", ref, "2026-11-02", "--repeat", "FREQ=DAILY", "--timezone", "UTC"},
		{"schedule", ref, "--repeat", "-"},
	} {
		_, stderr, err := clitest.RunCLIWithErr(t, env, dir, args...)
		ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
		assert.Equal(t, cli.KindValidation, ce.Kind)
		assert.Contains(t, stderr, "kata cron job create --parent")
	}
	assert.Empty(t, listRecurrencesViaHTTP(t, env, pid))
}

func TestScheduleRepeatHonorsIfMatch(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "conditional repeat")

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir, "schedule", "--if-match", "rev-99", ref, "2026-11-02", "--repeat", "FREQ=DAILY", "--timezone", "UTC")
	ce := clitest.RequireCLIError(t, err, cli.ExitConfirm)
	assert.Equal(t, cli.KindConfirm, ce.Kind)
	assert.Contains(t, stderr, "revision conflict")
	assert.Empty(t, listRecurrencesViaHTTP(t, env, pid))

	clitest.RunCLI(t, env, dir, "schedule", "--if-match", "1", ref, "2026-11-02", "--repeat", "FREQ=DAILY", "--timezone", "UTC")
	require.Len(t, listRecurrencesViaHTTP(t, env, pid), 1)

	_, _, err = clitest.RunCLIWithErr(t, env, dir, "schedule", "--if-match", "1", ref, "--repeat", "-")
	_ = clitest.RequireCLIError(t, err, cli.ExitConfirm)
	require.Len(t, listRecurrencesViaHTTP(t, env, pid), 1, "a stale --if-match must not stop the recurrence")
}

func TestScheduleRepeatUsageErrors(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "usage")

	_, _, err := clitest.RunCLIWithErr(t, env, dir, "schedule", ref, "--repeat", "FREQ=DAILY", "--timezone", "UTC")
	_ = clitest.RequireCLIError(t, err, cli.ExitUsage)
	_, _, err = clitest.RunCLIWithErr(t, env, dir, "schedule", ref, "2026-11-02", "--repeat", "-")
	_ = clitest.RequireCLIError(t, err, cli.ExitUsage)
	_, _, err = clitest.RunCLIWithErr(t, env, dir, "schedule", ref, "--repeat", "-", "--timezone", "UTC")
	_ = clitest.RequireCLIError(t, err, cli.ExitUsage)
	_, _, err = clitest.RunCLIWithErr(t, env, dir, "schedule", ref, "2026-11-02", "--timezone", "UTC")
	_ = clitest.RequireCLIError(t, err, cli.ExitUsage)
	_, _, err = clitest.RunCLIWithErr(t, env, dir, "schedule", ref)
	_ = clitest.RequireCLIError(t, err, cli.ExitUsage)
	assert.Empty(t, listRecurrencesViaHTTP(t, env, pid))
}

func TestShowPrintsTheRecurrenceAndJSONCarriesIt(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "weekly review")
	clitest.RunCLI(t, env, dir, "schedule", ref, "2026-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "Europe/Paris")

	text := clitest.RunCLI(t, env, dir, "show", ref)
	assert.Contains(t, text, "repeat: FREQ=WEEKLY, start 2026-11-02, timezone Europe/Paris, next 2026-11-09 once the latest task is done")

	raw := clitest.RunCLI(t, env, dir, "--json", "show", ref)
	var body struct {
		Recurrence recurrenceView `json:"recurrence"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &body))
	assert.NotEmpty(t, body.Recurrence.UID)
	assert.Equal(t, "FREQ=WEEKLY", body.Recurrence.RRule)
	assert.Equal(t, "2026-11-02", body.Recurrence.DTStart)
	assert.Equal(t, "Europe/Paris", body.Recurrence.Timezone)
	require.NotNil(t, body.Recurrence.NextOccurrenceKey)
	assert.Equal(t, "2026-11-09", *body.Recurrence.NextOccurrenceKey)
	assert.Positive(t, body.Recurrence.Revision)

	plain := clitest.CreateIssue(t, env, pid, "one-off")
	assert.NotContains(t, clitest.RunCLI(t, env, dir, "show", plain), "repeat:")
	assert.NotContains(t, clitest.RunCLI(t, env, dir, "--json", "show", plain), `"recurrence"`)
}

func TestScheduleRepeatAgentOutputStartsWithOK(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "agent output")

	start := clitest.RunCLI(t, env, dir, "--agent", "schedule", ref, "2026-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "UTC")
	change := clitest.RunCLI(t, env, dir, "--agent", "schedule", ref, "2026-11-09", "--repeat", "FREQ=DAILY")
	stop := clitest.RunCLI(t, env, dir, "--agent", "schedule", ref, "--repeat", "-")

	for action, out := range map[string]string{"started": start, "changed": change, "stopped": stop} {
		lines := strings.Split(strings.TrimSpace(out), "\n")
		require.Len(t, lines, 1, action)
		assert.Contains(t, lines[0], "OK schedule ref="+ref, action)
		assert.Contains(t, lines[0], "repeat="+action, action)
	}
	assert.Contains(t, start, "rrule=FREQ=WEEKLY")
}

func TestScheduleRepeatThroughAMovedIssuesOldRefUsesItsCurrentProject(t *testing.T) {
	isolateCallerZone(t)
	env, dir, source, target, issue := setupMoveCLIProjects(t)
	clitest.RunCLI(t, env, dir, "--project", source.Name, "move", issue.ShortID, target.Name)
	oldRef := source.Name + "#" + issue.ShortID

	clitest.RunCLI(t, env, dir, "schedule", oldRef, "2026-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "UTC")
	require.Empty(t, listRecurrencesViaHTTP(t, env, source.ID), "the old project must not gain a recurrence")
	recs := listRecurrencesViaHTTP(t, env, target.ID)
	require.Len(t, recs, 1)
	assert.Equal(t, "FREQ=WEEKLY", recs[0].RRule)

	shown := clitest.RunCLI(t, env, dir, "show", oldRef)
	assert.Contains(t, shown, "FREQ=WEEKLY", "show through the old ref must print the recurrence")

	clitest.RunCLI(t, env, dir, "schedule", oldRef, "2026-11-09", "--repeat", "FREQ=DAILY")
	recs = listRecurrencesViaHTTP(t, env, target.ID)
	require.Len(t, recs, 1, "a change must not start a second recurrence")
	assert.Equal(t, "FREQ=DAILY", recs[0].RRule)

	clitest.RunCLI(t, env, dir, "schedule", oldRef, "--repeat", "-")
	assert.Empty(t, listRecurrencesViaHTTP(t, env, target.ID))
}

func TestScheduleRepeatIfMatchLosesToACompetingWriteBeforeTheRecurrenceIsCreated(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "contended start")
	proxyURL := proxyBefore(t, env, func(r *http.Request) bool {
		return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/recurrences")
	}, func() { clitest.RunCLI(t, env, dir, "meta", "set", ref, "note", "competing") })

	_, stderr, err := runCLIAgainst(t, proxyURL, dir, "schedule", "--if-match", "1", ref, "2026-11-02", "--repeat", "FREQ=DAILY", "--timezone", "UTC")

	ce := clitest.RequireCLIError(t, err, cli.ExitConfirm)
	assert.Equal(t, cli.KindConfirm, ce.Kind)
	assert.Contains(t, stderr, "revision conflict")
	assert.Empty(t, listRecurrencesViaHTTP(t, env, pid), "the competing write must not be overwritten")
}

func TestScheduleRepeatReportsAMovedIssueWithItsCurrentProjectRef(t *testing.T) {
	isolateCallerZone(t)
	env, dir, source, target, issue := setupMoveCLIProjects(t)
	clitest.RunCLI(t, env, dir, "--project", source.Name, "move", issue.ShortID, target.Name)
	moved, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)

	out := clitest.RunCLI(t, env, dir, "schedule", source.Name+"#"+issue.ShortID, "2026-11-02", "--repeat", "FREQ=DAILY", "--timezone", "UTC")

	assert.True(t, strings.HasPrefix(out, target.Name+"#"+moved.ShortID+" repeat started"), out)
}

// olderDaemonProxy forwards to the daemon but reports an API version that
// predates the If-Match guard on starting a recurrence.
func olderDaemonProxy(t *testing.T, env *testenv.Env) string {
	t.Helper()
	return interceptingProxy(t, env, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v1/health" {
			return false
		}
		_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.36.0"}`))
		return true
	})
}

func TestScheduleRepeatIfMatchOnAnOlderDaemonOnlyBlocksStarting(t *testing.T) {
	isolateCallerZone(t)
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "older daemon")
	older := olderDaemonProxy(t, env)

	_, stderr, err := runCLIAgainst(t, older, dir, "schedule", "--if-match", "1", ref, "2026-11-02", "--repeat", "FREQ=DAILY", "--timezone", "UTC")
	require.Error(t, err, "starting needs the daemon guard")
	assert.Contains(t, stderr, "--if-match when starting a recurrence requires daemon API 0.37.0")
	assert.Empty(t, listRecurrencesViaHTTP(t, env, pid))

	clitest.RunCLI(t, env, dir, "schedule", "--if-match", "1", ref, "2026-11-02", "--repeat", "FREQ=DAILY", "--timezone", "UTC")
	rev := listRecurrencesViaHTTP(t, env, pid)
	require.Len(t, rev, 1)

	_, _, err = runCLIAgainst(t, older, dir, "schedule", "--if-match", "2", ref, "2026-11-09", "--repeat", "FREQ=WEEKLY")
	require.NoError(t, err, "a change uses the recurrence PATCH guard that older daemons have")
	assert.Equal(t, "FREQ=WEEKLY", listRecurrencesViaHTTP(t, env, pid)[0].RRule)
}

func TestStoppedSeries(t *testing.T) {
	for _, mode := range []string{"wontfix", "ended", "exhausted"} {
		t.Run(mode, func(t *testing.T) {
			env, dir, pid := clitest.SetupCLIWorkspace(t)
			parent := clitest.CreateIssue(t, env, pid, "Reports")
			ref := clitest.CreateIssue(t, env, pid, "Weekly review")
			clitest.RunCLI(t, env, dir, "edit", ref, "--parent", parent)
			rule := "FREQ=WEEKLY"
			if mode == "exhausted" {
				rule += ";COUNT=1"
			}
			schedule := []string{"schedule", ref, "2027-01-04", "--repeat", rule, "--timezone", "UTC"}
			clitest.RunCLI(t, env, dir, schedule...)
			if mode == "ended" {
				clitest.RunCLI(t, env, dir, "schedule", ref, "--repeat", "-")
			}
			out := clitest.RunCLI(t, env, dir, "close", ref, "--json", "--wontfix", "-m", "Skipping this week because the office is closed for the holiday.")
			var result struct {
				Hints []cli.Hint `json:"hints"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &result))
			var codes []string
			for _, hint := range result.Hints {
				codes = append(codes, hint.Code)
			}
			if mode != "wontfix" {
				assert.NotContains(t, codes, "recurrence_stopped")
				return
			}
			assert.ElementsMatch(t, []string{"parent_ready", "recurrence_stopped"}, codes)
			assert.Contains(t, out, "no next task was created for 2027-01-11")
			reopen := "`kata reopen [^`]*" + regexp.QuoteMeta(ref) + "`, then"
			if runtime.GOOS == "windows" {
				reopen = "`& 'kata' 'reopen' [^`]*'" + regexp.QuoteMeta(ref) + "'`, then"
			}
			assert.Regexp(t, reopen, out)
			assert.Contains(t, out, "--done and evidence (such as --commit, --pr, or --reviewed)")
			show := clitest.RunCLI(t, env, dir, "show", ref)
			assert.Contains(t, show, "stopped: closed as wontfix")
			assert.NotContains(t, show, "next 2027-01-11")
			assert.Contains(t, clitest.RunCLI(t, env, dir, schedule...), "stopped: closed as wontfix")
			reads := [][]string{{"--json", "show", ref}, append([]string{"--json"}, schedule...)}
			nextDate := func(args []string) any {
				var body struct {
					Recurrence map[string]any `json:"recurrence"`
				}
				require.NoError(t, json.Unmarshal([]byte(clitest.RunCLI(t, env, dir, args...)), &body))
				require.Contains(t, body.Recurrence, "next_occurrence_key")
				return body.Recurrence["next_occurrence_key"]
			}
			for _, args := range reads {
				assert.Nil(t, nextDate(args), "%v", args)
			}
			clitest.RunCLI(t, env, dir, "reopen", ref)
			for _, args := range reads {
				assert.Equal(t, "2027-01-11", nextDate(args), "%v", args)
			}
		})
	}
}

func TestShowNamesTheRestoreWhenTheLatestTaskWasDeleted(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	// A bare ref would resolve in the current folder's project, not the series'.
	other := clitest.InitBoundWorkspace(t, env.URL, "https://github.com/wesm/other.git")
	first := clitest.CreateIssue(t, env, pid, "Weekly review")
	clitest.RunCLI(t, env, dir, "schedule", first, "2027-01-04", "--repeat", "FREQ=WEEKLY", "--timezone", "UTC")
	closeDone := func(ref string) {
		t.Helper()
		clitest.RunCLI(t, env, dir, "close", ref, "--done", "-m", "Finished this week's review and recorded the outcome.", "--reviewed", "docs/weekly-review.md")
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
		require.NoError(t, json.Unmarshal([]byte(clitest.RunCLI(t, env, other, "--json", "show", "kata#"+first)), &body))
		require.Contains(t, body.Recurrence, "next_occurrence_key")
		return body.Recurrence["next_occurrence_key"]
	}
	closeDone(first)
	second := latest()
	require.NotEqual(t, first, second)
	assert.Equal(t, "2027-01-18", nextDate())

	clitest.RunCLI(t, env, dir, "delete", second, "--force", "--confirm", "DELETE kata#"+second)
	for _, mode := range []string{"--format=human", "--agent"} {
		show := clitest.RunCLI(t, env, other, mode, "show", "kata#"+first)
		assert.Contains(t, show, "stopped: the latest task was deleted")
		assert.Regexp(t, "restore[^`]*kata#"+second+"'?`", show)
		assert.NotContains(t, show, "next 2027-01-18")
	}
	assert.Nil(t, nextDate())

	clitest.RunCLI(t, env, other, "restore", "kata#"+second)
	assert.Equal(t, "2027-01-18", nextDate())
	closeDone(second)
	third := latest()
	require.NotEqual(t, second, third, "the restored task continues the series")

	clitest.RunCLI(t, env, dir, "purge", third, "--force", "--confirm", "PURGE kata#"+third)
	assert.NotContains(t, clitest.RunCLI(t, env, dir, "show", first), "kata restore", "a purged task cannot be restored")
}
