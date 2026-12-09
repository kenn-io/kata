package main

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func executeCronFleetCLI(t *testing.T, base string, args ...string) (string, error) {
	t.Helper()
	resetFlags(t)
	command := newRootCmd()
	var out, diagnostic bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&diagnostic)
	command.SetContext(contextWithBaseURL(t.Context(), base))
	command.SetArgs(append([]string{"--json", "cron"}, args...))
	err := command.Execute()
	return out.String(), err
}

type cronFleetCLIRun struct {
	projectID int64
	job       db.CronJob
	issue     db.Issue
	run       string
}

func observeCronFleetCLIRun(t *testing.T, env *testenv.Env, name, status, label, handle string) cronFleetCLIRun {
	t.Helper()
	p, err := env.DB.CreateProject(t.Context(), name)
	require.NoError(t, err)
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Inspect", Actor: "operator", Definition: cronCLIJob(t).Definition.Native()})
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: p.ID, Title: "Inspect", Author: "operator"})
	require.NoError(t, err)
	id := cronCLIUID(t)
	_, err = env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: p.ID, UID: id, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, IssueUID: &issue.UID, ExecutorLabel: &label, Teammate: &handle, Actor: "operator", Status: status, Summary: cron.Summary{Version: 1}})
	require.NoError(t, err)
	return cronFleetCLIRun{projectID: p.ID, job: job, issue: issue, run: id}
}

// Contract (#831 slice 2): --all reads jobs and runs across projects, run
// flags repeat like the API's, and KATA_TEAMMATE never becomes a filter.
func TestCronFleetCLIGlobalAndFilters(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "inherited-runner")
	env := testenv.New(t)
	a := observeCronFleetCLIRun(t, env, "example-project", "failed", "executor-a", "runner-a")
	b := observeCronFleetCLIRun(t, env, "other-project", "cancelled", "executor-b", "runner-b")
	jobs, err := executeCronFleetCLI(t, env.URL, "job", "list", "--all")
	require.NoError(t, err)
	require.Contains(t, jobs, a.job.UID)
	require.Contains(t, jobs, b.job.UID)
	all, err := executeCronFleetCLI(t, env.URL, "run", "list", "--all")
	require.NoError(t, err)
	require.Contains(t, all, a.run)
	require.Contains(t, all, b.run)
	for _, statusArgs := range [][]string{{"--status", "failed,cancelled"}, {"--status", "failed", "--status", "cancelled"}} {
		out, err := executeCronFleetCLI(t, env.URL, append([]string{"run", "list", "--all"}, statusArgs...)...)
		require.NoError(t, err)
		require.Contains(t, out, a.run)
		require.Contains(t, out, b.run)
	}
	filtered, err := executeCronFleetCLI(t, env.URL, "run", "list", "--all",
		"--status", "failed", "--status", "cancelled",
		"--executor-label", "executor-a", "--executor-label", "executor-b",
		"--issue-uid", strings.ToLower(a.issue.UID), "--issue-uid", b.issue.UID,
		"--by-teammate", "runner-b", "--since", "2000-01-01T00:00:00Z")
	require.NoError(t, err)
	require.NotContains(t, filtered, a.run)
	require.Contains(t, filtered, b.run)
	var page struct {
		Filters map[string]any `json:"filters"`
	}
	require.NoError(t, json.Unmarshal([]byte(filtered), &page))
	require.Equal(t, []any{"cancelled", "failed"}, page.Filters["status"])
	require.Equal(t, []any{"runner-b"}, page.Filters["teammate"])
	_, err = executeCronFleetCLI(t, env.URL, "run", "list", "--all", "--project", "example-project")
	require.ErrorContains(t, err, "--all")
}

// Contract: --all ignores the workspace project.
func TestCronFleetCLIAllIgnoresWorkspaceProject(t *testing.T) {
	env := testenv.New(t)
	a := observeCronFleetCLIRun(t, env, "spoke-project", "failed", "executor-a", "runner-a")
	b := observeCronFleetCLIRun(t, env, "other-project", "failed", "executor-a", "runner-a")
	_, err := env.DB.AttachAlias(t.Context(), a.projectID, "github.com/example/spoke-project", "git")
	require.NoError(t, err)
	workspace := testfix.InitGitRepo(t)
	testfix.RunGit(t, workspace, "remote", "add", "origin", "https://github.com/example/spoke-project.git")
	scoped := runCLI(t, env, workspace, "cron", "run", "list")
	require.Contains(t, scoped, a.run)
	require.NotContains(t, scoped, b.run)
	for _, resource := range []string{"run", "job"} {
		out := runCLI(t, env, workspace, "cron", resource, "list", "--all")
		for _, want := range map[string][]string{"run": {a.run, b.run}, "job": {a.job.UID, b.job.UID}}[resource] {
			require.Contains(t, out, want)
		}
	}
}

// Contract: an explicitly supplied empty filter is rejected, never dropped.
func TestCronFleetCLIRejectsExplicitEmptyFilters(t *testing.T) {
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	for _, flag := range []string{"--by-teammate", "--since", "--status", "--issue-uid", "--executor-label"} {
		_, _, err := executeCronCLI(t, env.URL, nil, "run", "list", flag, "")
		require.ErrorContains(t, err, strings.TrimPrefix(flag, "--"))
		_, err = executeCronFleetCLI(t, env.URL, "run", "list", "--all", flag, " ")
		require.Error(t, err, "%s blank with --all", flag)
	}
	_, err = executeCronFleetCLI(t, env.URL, "run", "list", "--all", "--status", "failed", "--status", "")
	require.ErrorContains(t, err, "--status")
	_, _, err = executeCronCLI(t, env.URL, nil, "run", "list", "--since", "24h")
	require.ErrorContains(t, err, "RFC 3339")
}

// Contract: invalid run filter values are rejected before any daemon request,
// like the existing --limit, --job-uid and --before-uid checks.
func TestCronFleetCLIRejectsInvalidFiltersBeforeDialing(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	for _, args := range [][]string{
		{"--project", "spoke-project", "--status", "bogus"},
		{"--project", "spoke-project", "--since", "24h"},
		{"--project", "spoke-project", "--issue-uid", "not-a-uid"},
		{"--all", "--status", "bogus"},
	} {
		_, err := executeCronFleetCLI(t, server.URL, append([]string{"run", "list"}, args...)...)
		var cliErr *cliError
		require.ErrorAs(t, err, &cliErr, "%v", args)
		require.Equal(t, ExitValidation, cliErr.ExitCode, "%v: %v", args, err)
	}
	require.Zero(t, requests.Load(), "filter validation must not contact the daemon")
}

// Contract: a daemon without the fleet routes gets the upgrade error, not a
// decode error from its 404.
func TestCronFleetCLIOldDaemon(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/health" {
			raw, _ := json.Marshal(map[string]any{"ok": true, "api_schema_version": "0.78.0"})
			_, _ = w.Write(raw)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"resource not found"}}`))
	}))
	t.Cleanup(server.Close)
	for _, resource := range []string{"run", "job"} {
		_, err := executeCronFleetCLI(t, server.URL, resource, "list", "--all")
		require.ErrorContains(t, err, cron.APIVersionFleetReads)
		require.NotContains(t, err.Error(), "resource not found")
	}
}

// Contract: an older daemon that ignores the new filters is detected through
// the missing echo; unfiltered reads still work against it.
func TestCronFleetCLIFilterEchoSkew(t *testing.T) {
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/cron/runs") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"runs":[]}`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	for _, args := range [][]string{nil, {"--status", "failed"}} {
		_, _, err = executeCronCLI(t, server.URL, nil, append([]string{"run", "list"}, args...)...)
		require.NoError(t, err, "%v", args)
	}
	for _, args := range [][]string{{"--issue-uid", "01ARZ3NDEKTSV4RRFFQ69G5FA0"}, {"--executor-label", "runner"}, {"--by-teammate", "runner"}, {"--since", "2000-01-01T00:00:00Z"}} {
		_, _, err = executeCronCLI(t, server.URL, nil, append([]string{"run", "list"}, args...)...)
		require.ErrorContains(t, err, "daemon does not support cron run filters", "%v", args)
	}
}

// Repeated teammate values select alternatives, including in a fleet read.
func TestCronFleetCLIRepeatedTeammates(t *testing.T) {
	env := testenv.New(t)
	a := observeCronFleetCLIRun(t, env, "example-project", "failed", "executor-a", "runner-a")
	b := observeCronFleetCLIRun(t, env, "other-project", "failed", "executor-b", "runner-b")
	out, err := executeCronFleetCLI(t, env.URL, "run", "list", "--all", "--by-teammate", "runner-a", "--by-teammate", "runner-b")
	require.NoError(t, err)
	require.Contains(t, out, a.run)
	require.Contains(t, out, b.run)
}

// Contract: the root --teammate flag is attribution only. Agent harnesses
// prepend it to every command, so it never filters a run list, and an empty
// value only suppresses KATA_TEAMMATE.
func TestCronFleetCLIRootTeammateNeverFilters(t *testing.T) {
	env := testenv.New(t)
	a := observeCronFleetCLIRun(t, env, "example-project", "failed", "executor-a", "runner-a")
	b := observeCronFleetCLIRun(t, env, "other-project", "failed", "executor-b", "runner-b")
	for _, handle := range []string{"runner-a", ""} {
		resetFlags(t)
		command := newRootCmd()
		var out, diagnostic bytes.Buffer
		command.SetOut(&out)
		command.SetErr(&diagnostic)
		command.SetContext(contextWithBaseURL(t.Context(), env.URL))
		command.SetArgs([]string{"--json", "--teammate", handle, "cron", "run", "list", "--all"})
		require.NoError(t, command.Execute(), "--teammate %q", handle)
		require.Contains(t, out.String(), a.run, "--teammate %q", handle)
		require.Contains(t, out.String(), b.run, "--teammate %q", handle)
	}
}
