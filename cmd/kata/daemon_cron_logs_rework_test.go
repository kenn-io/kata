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
		"dispatch.jsonl": {
			{"version": 1, "job_uid": "JOB-A", "reason": "idle", "n": 2},
			{"version": 1, "job_uid": "JOB-B", "reason": "delivered", "skipped": map[string]any{"count": 1}, "n": 3},
		},
	})
	resetFlags(t)
	out, _, err := executeRootCapture(t, t.Context(), "daemon", "logs", "--cron", "--job-uid", "job-a", "--reason", "skipped")
	require.NoError(t, err)
	require.Contains(t, out, `"n":1`)
	require.NotContains(t, out, `"n":2`)
	require.NotContains(t, out, `"n":3`, "another job's matching record is excluded")
	resetFlags(t)
	out, _, err = executeRootCapture(t, t.Context(), "daemon", "logs", "--cron")
	require.NoError(t, err)
	older, newer := strings.Index(out, `"n":1`), strings.Index(out, `"n":2`)
	require.NotEqual(t, -1, older, "unfiltered output keeps the rotated record")
	require.NotEqual(t, -1, newer, "unfiltered output keeps the current record")
	require.Less(t, older, newer)
	resetFlags(t)
	out, _, err = executeRootCapture(t, t.Context(), "daemon", "logs", "--cron", "--limit", "1")
	require.NoError(t, err)
	require.NotContains(t, out, `"n":1`)
	require.NotContains(t, out, `"n":2`)
	require.Contains(t, out, `"n":3`)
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

func TestDaemonCronLogsRejectsIncompatibleSelectors(t *testing.T) {
	setupHooksDir(t)
	for _, flags := range [][]string{
		{"--cron", "--tail"}, {"--hooks", "--cron"}, {"--cron", "--failed-only"}, {"--cron", "--event-type", "issue.created"},
		{"--cron", "--hook-index", "0"}, {"--hooks", "--job-uid", "job"}, {"--hooks", "--reason", "idle"},
	} {
		resetFlags(t)
		_, _, err := executeRootCapture(t, t.Context(), append([]string{"daemon", "logs"}, flags...)...)
		var usage *cliError
		require.ErrorAs(t, err, &usage, flags)
		require.Equal(t, ExitUsage, usage.ExitCode, flags)
		if flags[1] == "--tail" {
			require.Contains(t, usage.Message, "tail")
		}
	}
}

type daemonLogsFailWriter struct{}

func (daemonLogsFailWriter) Write([]byte) (int, error) { return 0, os.ErrClosed }

func TestDaemonCronLogsWriteFailureExit(t *testing.T) {
	home, hooks, hash := setupHooksDir(t)
	writeRuns(t, filepath.Join(home, "cron", hash), map[string][]map[string]any{"dispatch.jsonl": {{"version": 1, "reason": "idle"}}})
	writeRuns(t, hooks, map[string][]map[string]any{"runs.jsonl": {{"result": "ok"}}})
	for _, selector := range []string{"--cron", "--hooks"} {
		t.Run(selector, func(t *testing.T) {
			resetFlags(t)
			cmd := newRootCmd()
			cmd.SetOut(daemonLogsFailWriter{})
			code := executeRootCmd(t.Context(), cmd, []string{"daemon", "logs", selector}, &strings.Builder{})
			require.NotZero(t, code)
		})
	}
}

func TestDaemonCronLogsSuffixRules(t *testing.T) {
	home, hooks, hash := setupHooksDir(t)
	cronDir := filepath.Join(home, "cron", hash)
	writeRuns(t, cronDir, map[string][]map[string]any{
		"dispatch.jsonl.0":  {{"version": 1, "n": 0}},
		"dispatch.jsonl.-1": {{"version": 1, "n": -1}},
		"dispatch.jsonl.2":  {{"version": 1, "n": 2}},
		"dispatch.jsonl":    {{"version": 1, "n": 3}},
	})
	writeRuns(t, hooks, map[string][]map[string]any{
		"runs.jsonl.0":  {{"n": 0}},
		"runs.jsonl.-1": {{"n": -1}},
		"runs.jsonl.2":  {{"n": 2}},
		"runs.jsonl":    {{"n": 3}},
	})
	out, _, err := executeRootCapture(t, t.Context(), "daemon", "logs", "--cron")
	require.NoError(t, err)
	require.NotContains(t, out, `"n":0`)
	require.NotContains(t, out, `"n":-1`)
	require.Less(t, strings.Index(out, `"n":2`), strings.Index(out, `"n":3`))
	out, _, err = executeRootCapture(t, t.Context(), "daemon", "logs", "--hooks")
	require.NoError(t, err)
	require.Contains(t, out, `"n":0`)
	require.Contains(t, out, `"n":-1`)
}

func TestDaemonLogsOrderedFilesSuffixRules(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"stream.2", "stream.0", "stream.-1", "stream"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0600))
	}
	hooks, err := orderedNumberedLogFiles(filepath.Join(dir, "stream"), false)
	require.NoError(t, err)
	require.Equal(t, []string{filepath.Join(dir, "stream.2"), filepath.Join(dir, "stream.0"), filepath.Join(dir, "stream.-1"), filepath.Join(dir, "stream")}, hooks)
	cron, err := orderedNumberedLogFiles(filepath.Join(dir, "stream"), true)
	require.NoError(t, err)
	require.Equal(t, []string{filepath.Join(dir, "stream.2"), filepath.Join(dir, "stream")}, cron)
}
