package main

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
)

func executeDaemonCronLogs(t *testing.T, base string, args ...string) (string, string, error) {
	t.Helper()
	resetFlags(t)
	command := newRootCmd()
	var out, diagnostic bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&diagnostic)
	command.SetContext(contextWithBaseURL(t.Context(), base))
	command.SetArgs(append([]string{"daemon", "logs"}, args...))
	err := command.Execute()
	return out.String(), diagnostic.String(), err
}

func TestDaemonLogsCronPrintsTheSelectedDaemonsRecentEntries(t *testing.T) {
	apiVersion := api.CronDispatchLogAPIMinVersion
	newest := `{"project_id":1,"job_uid":"job-b","decision":{"at":"2026-01-01T00:02:00Z","definition_event_uid":"01J00000000000000000000002","reason":"parent_closed","delivered":0,"more":false,"field_from_a_newer_daemon":1}}`
	entries := `{"project_id":1,"job_uid":"job-a","decision":{"at":"2026-01-01T00:01:00Z","definition_event_uid":"01J00000000000000000000001","reason":"delivered","delivered":1,"more":false}},` + newest
	logReads := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"` + apiVersion + `"}`))
		case "/api/v1/cron/dispatch":
			logReads++
			_, _ = w.Write([]byte(`{"observing_since":"2026-01-01T00:00:00Z","entries":[` + entries + `]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	out, _, err := executeDaemonCronLogs(t, server.URL, "--cron", "--limit", "1")
	require.NoError(t, err)
	require.Equal(t, newest+"\n", out, "--limit keeps the newest entries as the daemon sent them")

	entries = ""
	out, diagnostic, err := executeDaemonCronLogs(t, server.URL, "--cron")
	require.NoError(t, err)
	require.Empty(t, out)
	require.Contains(t, diagnostic, "no cron dispatch changes since 2026-01-01T00:00:00Z")

	resetFlags(t)
	command := newRootCmd()
	command.SetOut(failingWriter{})
	command.SetErr(&bytes.Buffer{})
	command.SetContext(contextWithBaseURL(t.Context(), server.URL))
	command.SetArgs([]string{"daemon", "logs", "--cron"})
	entries = `{"project_id":1,"job_uid":"job-a","decision":{"at":"2026-01-01T00:01:00Z","definition_event_uid":"01J00000000000000000000001","reason":"delivered","delivered":1,"more":false}}`
	require.ErrorIs(t, command.Execute(), errDiskFull, "a lost write fails the command")

	for _, args := range [][]string{{"--cron", "--hooks"}, {"--cron", "--tail"}, {"--cron", "--limit", "0"}, {"--cron", "job-a"}} {
		_, _, err = executeDaemonCronLogs(t, server.URL, args...)
		require.Error(t, err, args)
	}
	apiVersion = "0.148.0"
	_, _, err = executeDaemonCronLogs(t, server.URL, "--cron")
	require.ErrorContains(t, err, "daemon logs --cron")
	require.Equal(t, 3, logReads, "refused invocations never read the log")
}

var errDiskFull = errors.New("disk full")

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errDiskFull }
