package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDaemonCronLogsChronologyAndFilters(t *testing.T) {
	home, _, hash := setupHooksDir(t)
	dir := filepath.Join(home, "cron", hash)
	writeRuns(t, dir, map[string][]map[string]any{
		"dispatch.jsonl.1": {{"version": 1, "job_uid": "JOB-A", "reason": "delivered", "skipped": map[string]any{"count": 2}, "n": 1}},
		"dispatch.jsonl":   {{"version": 1, "job_uid": "JOB-A", "reason": "idle", "n": 2}},
	})
	resetFlags(t)
	out, _, err := executeRootCapture(t, t.Context(), "daemon", "logs", "--cron", "--job-uid", "job-a", "--reason", "skipped")
	require.NoError(t, err)
	require.Contains(t, out, `"n":1`)
	require.NotContains(t, out, `"n":2`)
	resetFlags(t)
	out, _, err = executeRootCapture(t, t.Context(), "daemon", "logs", "--cron")
	require.NoError(t, err)
	require.Less(t, strings.Index(out, `"n":1`), strings.Index(out, `"n":2`))
	resetFlags(t)
	out, _, err = executeRootCapture(t, t.Context(), "daemon", "logs", "--cron", "--limit", "1")
	require.NoError(t, err)
	require.NotContains(t, out, `"n":1`)
	require.Contains(t, out, `"n":2`)
}

func TestDaemonCronLogsSkipsUnsupportedRecords(t *testing.T) {
	home, _, hash := setupHooksDir(t)
	dir := filepath.Join(home, "cron", hash)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dispatch.jsonl"), []byte("{\"version\":1,\"reason\":\"idle\"}\n{\"version\":9223372036854775808}\n{\"version\":2}\n{\"version\":\"1\"}\n{}\n{\"version\":1}"), 0o600))
	resetFlags(t)
	out, warnings, err := executeRootCapture(t, t.Context(), "daemon", "logs", "--cron")
	require.NoError(t, err)
	require.Contains(t, out, `"reason":"idle"`)
	require.NotContains(t, out, "9223372036854775808")
	require.Equal(t, 5, len(strings.Split(strings.TrimSpace(warnings), "\n")))
}

func TestDaemonCronLogsTailUnsupported(t *testing.T) {
	setupHooksDir(t)
	resetFlags(t)
	_, _, err := executeRootCapture(t, t.Context(), "daemon", "logs", "--cron", "--tail")
	var usage *cliError
	require.ErrorAs(t, err, &usage)
	require.Equal(t, ExitUsage, usage.ExitCode)
	require.Contains(t, usage.Message, "tail")
}

func TestDaemonCronLogsRejectsIncompatibleSelectors(t *testing.T) {
	setupHooksDir(t)
	for _, flags := range [][]string{
		{"--hooks", "--cron"}, {"--cron", "--failed-only"}, {"--cron", "--event-type", "issue.created"},
		{"--cron", "--hook-index", "0"}, {"--hooks", "--job-uid", "job"}, {"--hooks", "--reason", "idle"},
	} {
		resetFlags(t)
		_, _, err := executeRootCapture(t, t.Context(), append([]string{"daemon", "logs"}, flags...)...)
		var usage *cliError
		require.ErrorAs(t, err, &usage, flags)
		require.Equal(t, ExitUsage, usage.ExitCode, flags)
	}
}
