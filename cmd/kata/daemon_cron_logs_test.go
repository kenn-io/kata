package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
)

func executeDaemonCronLogs(t *testing.T, base string, args ...string) (string, error) {
	t.Helper()
	resetFlags(t)
	command := newRootCmd()
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&bytes.Buffer{})
	command.SetContext(contextWithBaseURL(t.Context(), base))
	command.SetArgs(append([]string{"daemon", "logs"}, args...))
	err := command.Execute()
	return out.String(), err
}

func TestDaemonLogsCronPrintsTheSelectedDaemonsRecentEntries(t *testing.T) {
	apiVersion := api.CronDispatchLogAPIMinVersion
	logReads := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"` + apiVersion + `"}`))
		case "/api/v1/cron/dispatch":
			logReads++
			_, _ = w.Write([]byte(`{"observing_since":"2026-01-01T00:00:00Z","entries":[` +
				`{"project_id":1,"job_uid":"job-a","decision":{"reason":"delivered","delivered":1}},` +
				`{"project_id":1,"job_uid":"job-b","decision":{"reason":"parent_closed","delivered":0}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	out, err := executeDaemonCronLogs(t, server.URL, "--cron", "--limit", "1")
	require.NoError(t, err)
	require.Equal(t, `{"project_id":1,"job_uid":"job-b","decision":{"reason":"parent_closed","delivered":0}}`+"\n", out)

	for _, args := range [][]string{{"--cron", "--hooks"}, {"--cron", "--tail"}, {"--cron", "--limit", "0"}} {
		_, err = executeDaemonCronLogs(t, server.URL, args...)
		require.Error(t, err, args)
	}
	apiVersion = "0.148.0"
	_, err = executeDaemonCronLogs(t, server.URL, "--cron")
	require.ErrorContains(t, err, "daemon logs --cron")
	require.Equal(t, 1, logReads, "refused invocations never read the log")
}
