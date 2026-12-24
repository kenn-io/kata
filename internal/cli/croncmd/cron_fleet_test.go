package croncmd

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func executeCronFleetCLI(t *testing.T, base string, args ...string) (string, error) {
	t.Helper()
	out, _, err := executeCronCLIMode(t, base, nil, true, false, args...)
	return out, err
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

// Contract (#831 slice 2 + #682): --all reads jobs and runs across projects,
// job list carries last_runs and filters by --status, run flags repeat like
// the API's, and KATA_TEAMMATE never becomes a filter.
func TestCronFleetCLIGlobalAndFilters(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "inherited-runner")
	env := testenv.New(t)
	a := observeCronFleetCLIRun(t, env, "example-project", "failed", "executor-a", "runner-a")
	b := observeCronFleetCLIRun(t, env, "other-project", "cancelled", "executor-b", "runner-b")
	idleJob, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: a.projectID, Name: "Idle", Actor: "operator", Definition: cronCLIJob(t).Definition.Native()})
	require.NoError(t, err)

	jobs, err := executeCronFleetCLI(t, env.URL, "job", "list", "--all")
	require.NoError(t, err)
	require.Contains(t, jobs, a.job.UID)
	require.Contains(t, jobs, b.job.UID)
	require.Contains(t, jobs, idleJob.UID)
	var jobPage struct {
		Jobs []struct {
			UID string `json:"uid"`
		} `json:"jobs"`
		LastRuns map[string]struct {
			UID string `json:"uid"`
		} `json:"last_runs"`
	}
	require.NoError(t, json.Unmarshal([]byte(jobs), &jobPage))
	require.Equal(t, a.run, jobPage.LastRuns[a.job.UID].UID)
	require.Equal(t, b.run, jobPage.LastRuns[b.job.UID].UID)
	require.NotContains(t, jobPage.LastRuns, idleJob.UID)

	failedOrNever, err := executeCronFleetCLI(t, env.URL, "job", "list", "--all", "--status", "failed,never_ran")
	require.NoError(t, err)
	require.Contains(t, failedOrNever, a.job.UID)
	require.Contains(t, failedOrNever, idleJob.UID)
	require.NotContains(t, failedOrNever, b.job.UID)

	all, err := executeCronFleetCLI(t, env.URL, "run", "list", "--all")
	require.NoError(t, err)
	require.Contains(t, all, a.run)
	require.Contains(t, all, b.run)
	filtered, err := executeCronFleetCLI(t, env.URL, "run", "list", "--all",
		"--status", "failed", "--status", "cancelled",
		"--executor-label", "executor-a", "--executor-label", "executor-b",
		"--issue-uid", strings.ToLower(a.issue.UID), "--issue-uid", b.issue.UID,
		"--by-teammate", "runner-a", "--by-teammate", "runner-b", "--since", "2000-01-01T00:00:00Z")
	require.NoError(t, err)
	require.Contains(t, filtered, a.run)
	require.Contains(t, filtered, b.run)
	var page struct {
		Filters map[string]any `json:"filters"`
	}
	require.NoError(t, json.Unmarshal([]byte(filtered), &page))
	require.Equal(t, []any{"cancelled", "failed"}, page.Filters["status"])
	require.Equal(t, []any{"runner-a", "runner-b"}, page.Filters["teammate"])
	require.Equal(t, []any{"executor-a", "executor-b"}, page.Filters["executor_label"])
	issueIDs := []string{a.issue.UID, b.issue.UID}
	slices.Sort(issueIDs)
	require.Equal(t, []any{issueIDs[0], issueIDs[1]}, page.Filters["issue_uid"])
	require.Equal(t, "2000-01-01T00:00:00Z", page.Filters["since"])
	for _, handle := range []string{"runner-a", ""} {
		clitest.ResetFlags(t)
		command := clitest.NewRootCmd()
		var out, diagnostic bytes.Buffer
		command.SetOut(&out)
		command.SetErr(&diagnostic)
		command.SetContext(clitest.ContextWithBaseURL(t.Context(), env.URL))
		command.SetArgs([]string{"--json", "--teammate", handle, "cron", "run", "list", "--all"})
		require.NoError(t, command.Execute())
		require.Contains(t, out.String(), a.run)
		require.Contains(t, out.String(), b.run)
	}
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
	scoped := realdaemon.RunCLI(t, env, workspace, "cron", "run", "list")
	require.Contains(t, scoped, a.run)
	require.NotContains(t, scoped, b.run)
	for _, tc := range []struct {
		resource string
		want     []string
	}{{"run", []string{a.run, b.run}}, {"job", []string{a.job.UID, b.job.UID}}} {
		out := realdaemon.RunCLI(t, env, workspace, "cron", tc.resource, "list", "--all")
		for _, want := range tc.want {
			require.Contains(t, out, want)
		}
	}
}

// Contract: invalid filters fail validation before contacting the daemon.
func TestCronFleetCLIRejectsInvalidFiltersBeforeDialing(t *testing.T) {
	cases := [][]string{
		{"job", "list", "--status", " "},
		{"job", "list", "--status", "bogus"},
		{"job", "list", "--status", "failed,"},
	}
	for _, flag := range []string{"--by-teammate", "--since", "--status", "--issue-uid", "--executor-label"} {
		cases = append(cases, []string{"run", "list", flag, " "})
	}
	cases = append(cases,
		[]string{"run", "list", "--status", "bogus"},
		[]string{"run", "list", "--since", "24h"},
		[]string{"run", "list", "--issue-uid", "not-a-uid"},
	)
	for _, args := range cases {
		_, _, err := executeCronCLI(t, "http://127.0.0.1:1", nil, args...)
		var cliErr *cli.Error
		require.ErrorAs(t, err, &cliErr, "%v", args)
		require.Equal(t, cli.ExitValidation, cliErr.ExitCode, "%v: %v", args, err)
	}
}

// Contract: a daemon without fleet reads or job status filters gets the upgrade
// error, not a 404 or silently unfiltered response.
func TestCronFleetCLIOldDaemon(t *testing.T) {
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	version := "0.108.0"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			w.Header().Set("Content-Type", "application/json")
			raw, _ := json.Marshal(map[string]any{"ok": true, "api_schema_version": version})
			_, _ = w.Write(raw)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	for _, resource := range []string{"run", "job"} {
		_, err := executeCronFleetCLI(t, server.URL, resource, "list", "--all")
		require.ErrorContains(t, err, cron.APIVersionFleetReads)
		require.NotContains(t, err.Error(), "resource not found")
	}
	for _, args := range [][]string{
		{"--issue-uid", "01ARZ3NDEKTSV4RRFFQ69G5FA0"},
		{"--executor-label", "runner"},
		{"--by-teammate", "runner"},
		{"--since", "2000-01-01T00:00:00Z"},
	} {
		_, _, err = executeCronCLI(t, server.URL, nil, append([]string{"run", "list"}, args...)...)
		require.ErrorContains(t, err, cron.APIVersionFleetReads, "%v", args)
	}
	// Unfiltered run list still works against 0.108.0.
	_, _, err = executeCronCLI(t, server.URL, nil, "run", "list")
	require.NoError(t, err)

	// 0.116.0 supports fleet reads but not job --status.
	version = "0.116.0"
	_, _, err = executeCronCLI(t, server.URL, nil, "job", "list", "--status", "failed")
	require.ErrorContains(t, err, cron.APIVersionJobLastRun)
}
