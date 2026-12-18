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

func TestDaemonLogsCronPrintsTheSelectedDaemonsRecentEntries(t *testing.T) {
	apiVersion := api.CronDispatchLogAPIMinVersion
	older := `{"project_id":1,"job_uid":"job-a","decision":{"at":"2026-01-01T00:01:00Z","definition_event_uid":"01J00000000000000000000001","reason":"delivered","delivered":1,"more":false}}`
	newest := `{"project_id":1,"job_uid":"job-b","decision":{"at":"2026-01-01T00:02:00Z","definition_event_uid":"01J00000000000000000000002","reason":"parent_closed","delivered":0,"more":false,"field_from_a_newer_daemon":1}}`
	entries := older + "," + newest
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
	ctx := contextWithBaseURL(t.Context(), server.URL)

	// --daemon is accepted: the log lives in the selected daemon, not KATA_HOME.
	out, _, err := executeRootCapture(t, ctx, "--daemon", "work", "daemon", "logs", "--cron", "--limit", "1")
	require.NoError(t, err)
	require.Equal(t, newest+"\n", out, "--limit keeps the newest entries as the daemon sent them")
	out, _, err = executeRootCapture(t, ctx, "--agent", "daemon", "logs", "--cron", "--limit", "1")
	require.NoError(t, err)
	require.Contains(t, out, "OK daemon_log ")
	require.Contains(t, out, "job_uid=job-b")

	resetFlags(t)
	command := newRootCmd()
	command.SetOut(failingWriter{})
	command.SetErr(&bytes.Buffer{})
	command.SetContext(ctx)
	command.SetArgs([]string{"daemon", "logs", "--cron"})
	require.ErrorIs(t, command.Execute(), errDiskFull, "a lost write fails the command")

	entries = ""
	out, diagnostic, err := executeRootCapture(t, ctx, "daemon", "logs", "--cron")
	require.NoError(t, err)
	require.Empty(t, out)
	require.Contains(t, diagnostic, "no cron dispatch changes since 2026-01-01T00:00:00Z")

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--cron", "--hooks"}, "select exactly one of --hooks or --cron"},
		{[]string{"--cron", "--tail"}, "--tail applies only to --hooks"},
		{[]string{"--cron", "job-a"}, "unknown command"},
	} {
		_, _, err = executeRootCapture(t, ctx, append([]string{"daemon", "logs"}, tc.args...)...)
		require.ErrorContains(t, err, tc.want, tc.args)
	}
	apiVersion = "0.148.0"
	_, _, err = executeRootCapture(t, ctx, "daemon", "logs", "--cron")
	require.ErrorContains(t, err, "daemon logs --cron")
	require.Equal(t, 4, logReads, "refused invocations never read the log")
}

var errDiskFull = errors.New("disk full")

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errDiskFull }
