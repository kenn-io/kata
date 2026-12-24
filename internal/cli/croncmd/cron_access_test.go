package croncmd

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronAccessCommands(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("owner-test-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	team, _, err := env.DB.CreateTeam(t.Context(), "operators", "owner")
	require.NoError(t, err)
	require.Equal(t, "OK cron-access project=example-project revision=0 define=any observe=any\n", realdaemon.RequireCmdOutput(t, env, "--agent", "cron", "access", "show", project.Name))
	out := realdaemon.RequireCmdOutput(t, env, "--json", "cron", "access", "set", project.Name, "--define", "teams", "--define-team", "operators")
	var result struct {
		Policy db.ProjectCronAccessPolicy `json:"policy"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	require.Equal(t, []string{team.UID}, result.Policy.Define.TeamUIDs)
	require.Equal(t, "any", result.Policy.Observe.Mode)
	require.Equal(t, int64(1), result.Policy.Revision)
	require.Equal(t, "OK cron-access project=example-project revision=2 define=teams observe=teams define_teams="+team.UID+"\n", realdaemon.RequireCmdOutput(t, env, "--agent", "cron", "access", "set", project.Name, "--observe", "teams"))
	out = realdaemon.RequireCmdOutput(t, env, "--json", "cron", "access", "set", project.Name, "--observe-team", team.UID)
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	require.Equal(t, []string{team.UID}, result.Policy.Observe.TeamUIDs)
	require.Equal(t, []string{team.UID}, result.Policy.Define.TeamUIDs)
	realdaemon.RequireCmdOutput(t, env, "cron", "access", "set", project.Name, "--define", "any")
	policy, err := env.DB.CronAccessPolicy(t.Context(), project.UID)
	require.NoError(t, err)
	require.Equal(t, "any", policy.Define.Mode)
	require.Empty(t, policy.Define.TeamUIDs)
	require.Equal(t, []string{team.UID}, policy.Observe.TeamUIDs)
}

func TestCronAccessSetListsTeamsOnce(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("owner-test-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	authors, _, err := env.DB.CreateTeam(t.Context(), "authors", "owner")
	require.NoError(t, err)
	runtimes, _, err := env.DB.CreateTeam(t.Context(), "runtimes", "owner")
	require.NoError(t, err)
	observers, _, err := env.DB.CreateTeam(t.Context(), "observers", "owner")
	require.NoError(t, err)
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var lists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/teams" {
			lists.Add(1)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	cliEnv := *env
	cliEnv.URL = server.URL
	realdaemon.RequireCmdOutput(t, &cliEnv, "cron", "access", "set", project.Name,
		"--define", "teams", "--define-team", "authors", "--define-team", runtimes.UID,
		"--observe", "teams", "--observe-team", "observers")
	policy, err := env.DB.CronAccessPolicy(t.Context(), project.UID)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{authors.UID, runtimes.UID}, policy.Define.TeamUIDs)
	require.Equal(t, []string{observers.UID}, policy.Observe.TeamUIDs)
	require.EqualValues(t, 1, lists.Load(), "team selectors should share one list request")
}

// The CLI must preserve a competing edit rather than silently retry stale CAS.
func TestCronAccessCommandConflict(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("owner-test-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	writes := 0
	proxy.ModifyResponse = func(response *http.Response) error {
		if response.Request.Method == http.MethodGet && response.Request.URL.Path == "/api/v1/projects/"+fmt.Sprint(project.ID)+"/cron/access" {
			policy, err := env.DB.CronAccessPolicy(response.Request.Context(), project.UID)
			if err != nil {
				return err
			}
			policy.Observe = db.CronGrant{Mode: "teams"}
			_, _, err = env.DB.SetCronAccessPolicy(response.Request.Context(), policy, "owner")
			return err
		}
		return nil
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			writes++
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	cliEnv := *env
	cliEnv.URL = server.URL
	_, err = realdaemon.RunCmdOutput(t, &cliEnv, "--json", "cron", "access", "set", project.Name, "--define", "teams")
	var failure *cli.Error
	require.True(t, errors.As(err, &failure))
	require.Equal(t, cli.ExitConflict, failure.ExitCode)
	require.Equal(t, "revision_conflict", failure.Code)
	require.Equal(t, 1, writes)
	current, err := env.DB.CronAccessPolicy(t.Context(), project.UID)
	require.NoError(t, err)
	require.Equal(t, "any", current.Define.Mode)
	require.Equal(t, "teams", current.Observe.Mode)
}

// An older daemon has no access route; the CLI names the required API instead
// of surfacing a bare 404.
func TestCronAccessDaemonCompatibility(t *testing.T) {
	var accessCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = io.WriteString(w, `{"api_schema_version":"0.106.0"}`)
		case "/api/v1/projects":
			_, _ = io.WriteString(w, `{"projects":[{"id":7,"name":"spoke-project"}]}`)
		case "/api/v1/projects/resolve":
			_, _ = io.WriteString(w, `{"project_id":7,"name":"spoke-project"}`)
		case "/api/v1/projects/7":
			_, _ = io.WriteString(w, `{"project":{"id":7,"name":"spoke-project"}}`)
		default:
			accessCalls.Add(1)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	for _, args := range [][]string{{"access", "show", "spoke-project"}, {"access", "set", "spoke-project", "--define", "any"}} {
		_, _, err := executeCronCLI(t, server.URL, nil, args...)
		require.ErrorContains(t, err, cli.APIVersionCronAccess)
	}
	require.Zero(t, accessCalls.Load())
}
