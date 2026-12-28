package synccmd

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/syncfixture"
	"go.kenn.io/kata/internal/githubsync"
)

func TestGitHubSyncEnableExplicitRepoForwardsHostRepoAndInterval(t *testing.T) {
	f := realdaemon.NewGitHubSyncCLIFixture(t)

	out := realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "enable",
		"--host", "github.example",
		"--repo", "example-owner/example-repo",
		"--interval", "10m",
		"--title-prefix=false")

	assert.Contains(t, out, "GitHub sync enabled")
	assert.Equal(t, []clitest.GitHubSyncFetcherCall{{
		Host:  "github.example",
		Owner: "example-owner",
		Repo:  "example-repo",
	}}, f.Fetcher.Calls)
	binding, err := syncfixture.SingleIssueSyncBinding(t.Context(), f.Env.DB, f.ProjectID)
	require.NoError(t, err)
	assert.True(t, binding.Enabled)
	assert.Equal(t, "github", binding.Provider)
	assert.Equal(t, "example-owner/example-repo", binding.DisplayName)
	assert.JSONEq(t, `{"host":"github.example","owner":"example-owner","repo":"example-repo","repo_id":12345,"title_prefix":false}`, string(binding.Config))
	assert.Equal(t, 600, binding.IntervalSeconds)
}

func TestGitHubSyncEnableDefaultsHostForExplicitRepo(t *testing.T) {
	f := realdaemon.NewGitHubSyncCLIFixture(t)

	out := realdaemon.RunCLI(t, f.Env, f.Dir, "--agent", "sync", "github", "enable",
		"--repo", "example-owner/example-repo")

	assert.True(t, strings.HasPrefix(out, "OK github-sync "), out)
	assert.Equal(t, []clitest.GitHubSyncFetcherCall{{
		Host:  "github.com",
		Owner: "example-owner",
		Repo:  "example-repo",
	}}, f.Fetcher.Calls)
}

func TestGitHubSyncEnableResolvesRepoFromProjectGitAlias(t *testing.T) {
	t.Setenv("KATA_GITHUB_SYNC_ALLOWED_HOSTS", "github.example")
	f := realdaemon.NewGitHubSyncCLIFixture(t)
	_, err := f.Env.DB.AttachAlias(t.Context(), f.ProjectID, "github.example/example-owner/example-repo", "git")
	require.NoError(t, err)

	out := realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "enable")

	assert.Contains(t, out, "GitHub sync enabled")
	assert.Equal(t, []clitest.GitHubSyncFetcherCall{{
		Host:  "github.example",
		Owner: "example-owner",
		Repo:  "example-repo",
	}}, f.Fetcher.Calls)
}

func TestGitHubSyncEnableFiltersInferredRepoByHost(t *testing.T) {
	t.Setenv("KATA_GITHUB_SYNC_ALLOWED_HOSTS", "github.example")
	f := realdaemon.NewGitHubSyncCLIFixture(t)
	_, err := f.Env.DB.AttachAlias(t.Context(), f.ProjectID, "github.com/example-owner/public-repo", "git")
	require.NoError(t, err)
	_, err = f.Env.DB.AttachAlias(t.Context(), f.ProjectID, "github.example/example-owner/enterprise-repo", "git")
	require.NoError(t, err)

	out := realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "enable", "--host", "github.example")

	assert.Contains(t, out, "GitHub sync enabled")
	assert.Equal(t, []clitest.GitHubSyncFetcherCall{{
		Host:  "github.example",
		Owner: "example-owner",
		Repo:  "enterprise-repo",
	}}, f.Fetcher.Calls)
}

func TestGitHubSyncEnableRejectsMissingAndAmbiguousInferredRepo(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		f := realdaemon.NewGitHubSyncCLIFixture(t)

		_, stderr, err := realdaemon.RunCLIWithErr(t, f.Env, f.Dir, "sync", "github", "enable")

		ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
		assert.Contains(t, ce.Message, "could not infer GitHub repository")
		assert.Contains(t, stderr, "could not infer GitHub repository")
	})

	t.Run("ambiguous", func(t *testing.T) {
		t.Setenv("KATA_GITHUB_SYNC_ALLOWED_HOSTS", "github.example")
		f := realdaemon.NewGitHubSyncCLIFixture(t)
		_, err := f.Env.DB.AttachAlias(t.Context(), f.ProjectID, "github.com/example-owner/one", "git")
		require.NoError(t, err)
		_, err = f.Env.DB.AttachAlias(t.Context(), f.ProjectID, "github.example/example-owner/two", "git")
		require.NoError(t, err)

		_, stderr, err := realdaemon.RunCLIWithErr(t, f.Env, f.Dir, "sync", "github", "enable")

		ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
		assert.Contains(t, ce.Message, "ambiguous GitHub repository")
		assert.Contains(t, stderr, "ambiguous GitHub repository")
	})
}

func TestIssueSyncStatusDisableAndOnceUseDaemonEndpointsAndOutputModes(t *testing.T) {
	f := realdaemon.NewGitHubSyncCLIFixture(t)
	realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "enable", "--repo", "example-owner/example-repo")
	binding, err := syncfixture.SingleIssueSyncBinding(t.Context(), f.Env.DB, f.ProjectID)
	require.NoError(t, err)
	now := time.Now().UTC()
	_, claimed, err := f.Env.DB.ClaimIssueSyncBinding(t.Context(), binding.ID, "github", now.Add(-time.Minute), now.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	_, err = f.Env.DB.RecordIssueSyncError(t.Context(), db.IssueSyncErrorParams{
		BindingID: binding.ID,
		StartedAt: now.Add(-time.Minute),
		At:        now,
		Error:     "GitHub API unavailable",
	})
	require.NoError(t, err)

	statusOut := realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "status")
	assert.Contains(t, statusOut, "GitHub sync enabled")
	assert.Contains(t, statusOut, "GitHub API unavailable")

	agentOut := realdaemon.RunCLI(t, f.Env, f.Dir, "--agent", "sync", "github", "status")
	assert.True(t, strings.HasPrefix(agentOut, "OK github-sync "), agentOut)
	assert.NotContains(t, agentOut, "\n", "agent output must be one line")

	jsonOut := realdaemon.RunCLI(t, f.Env, f.Dir, "--json", "sync", "github", "status")
	var statusBody struct {
		Binding *struct {
			Provider    string         `json:"provider"`
			DisplayName string         `json:"display_name"`
			Config      map[string]any `json:"config"`
		} `json:"binding"`
		Status struct {
			LastError string `json:"last_error"`
		} `json:"status"`
	}
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &statusBody))
	require.NotNil(t, statusBody.Binding)
	assert.Equal(t, "github", statusBody.Binding.Provider)
	assert.Equal(t, "example-owner/example-repo", statusBody.Binding.DisplayName)
	assert.Equal(t, "example-owner", statusBody.Binding.Config["owner"])
	assert.Equal(t, "example-repo", statusBody.Binding.Config["repo"])
	assert.Equal(t, true, statusBody.Binding.Config["title_prefix"])
	assert.Equal(t, "GitHub API unavailable", statusBody.Status.LastError)

	onceOut := realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "once")
	assert.Contains(t, onceOut, "GitHub sync ran")
	assert.Contains(t, onceOut, "created=2")
	assert.Equal(t, int64(1), f.Runner.Runs)

	disableOut := realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "disable")
	assert.Contains(t, disableOut, "GitHub sync disabled")
	disabled, err := syncfixture.SingleIssueSyncBinding(t.Context(), f.Env.DB, f.ProjectID)
	require.NoError(t, err)
	assert.False(t, disabled.Enabled)
}

func TestGitHubSyncOnceAllowsLongRunningRequest(t *testing.T) {
	f := realdaemon.NewGitHubSyncCLIFixture(t)
	realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "enable", "--repo", "example-owner/example-repo")
	f.Runner.Delay = 250 * time.Millisecond
	t.Setenv("KATA_HTTP_TIMEOUT", "100ms")

	out := realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "once")

	assert.Contains(t, out, "GitHub sync ran")
	assert.Equal(t, int64(1), f.Runner.Runs)
}

func TestGitHubSyncSinceEnableAndValidation(t *testing.T) {
	f := realdaemon.NewGitHubSyncCLIFixture(t)
	realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "enable", "--repo", "example-owner/example-repo", "--since", "2026-01-01")
	binding, err := syncfixture.SingleIssueSyncBinding(t.Context(), f.Env.DB, f.ProjectID)
	require.NoError(t, err)
	assert.Contains(t, string(binding.Config), `"since":"2026-01-01T00:00:00Z"`)
	_, _, err = realdaemon.RunCLIWithErr(t, f.Env, f.Dir, "sync", "github", "enable", "--repo", "example-owner/example-repo", "--since", "bad")
	_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Len(t, f.Fetcher.Calls, 1, "invalid cutoff must reject before repository lookup")
	realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "enable", "--repo", "example-owner/example-repo", "--interval", "10m")
	binding, err = syncfixture.SingleIssueSyncBinding(t.Context(), f.Env.DB, f.ProjectID)
	require.NoError(t, err)
	assert.Contains(t, string(binding.Config), `"since":"2026-01-01T00:00:00Z"`)
	assert.Equal(t, 600, binding.IntervalSeconds)

	realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "enable", "--repo", "example-owner/example-repo", "--since=")
	binding, err = syncfixture.SingleIssueSyncBinding(t.Context(), f.Env.DB, f.ProjectID)
	require.NoError(t, err)
	assert.NotContains(t, string(binding.Config), `"since"`)
}

func TestGitHubSyncProgressDetailedStatusAllModes(t *testing.T) {
	f := realdaemon.NewGitHubSyncCLIFixture(t)
	realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "enable", "--repo", "example-owner/example-repo", "--since", "2026-01-01")
	binding, err := syncfixture.SingleIssueSyncBinding(t.Context(), f.Env.DB, f.ProjectID)
	require.NoError(t, err)
	at := time.Now().UTC().Truncate(time.Millisecond)
	_, claimed, err := f.Env.DB.ClaimIssueSyncBinding(t.Context(), binding.ID, "github", at, at.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	f.Progress.Begin(binding.ID, at)
	f.Progress.Update(binding.ID, at, "issues", 200, 0, at.Add(time.Second))
	human := realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "status")
	for _, want := range []string{"GitHub sync running", "example-owner/example-repo", "issues", "200", "Since:", "Last attempt:", "Started:", "No successful run yet"} {
		assert.Contains(t, human, want)
	}
	agent := realdaemon.RunCLI(t, f.Env, f.Dir, "--agent", "sync", "github", "status")
	for _, want := range []string{"state=running", "phase=issues", "completed=200", "total=0", "since=2026-01-01T00:00:00Z", "last_attempt_at=", "sync_started_at=", "interval_seconds=300"} {
		assert.Contains(t, agent, want)
	}
	raw := realdaemon.RunCLI(t, f.Env, f.Dir, "--json", "sync", "github", "status")
	var body struct {
		Status struct {
			State    string
			Progress struct {
				Phase     string
				Completed int
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &body))
	assert.Equal(t, "running", body.Status.State)
	assert.Equal(t, "issues", body.Status.Progress.Phase)
	assert.Equal(t, 200, body.Status.Progress.Completed)
	f.Progress.Finish(binding.ID, at)
	human = realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "status")
	assert.Contains(t, human, "GitHub sync running")
	assert.NotContains(t, human, "Progress:")
}

func TestGitHubSyncDetailedStatusLabelsPreviousSuccessAfterFailure(t *testing.T) {
	f := realdaemon.NewGitHubSyncCLIFixture(t)
	realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "enable", "--repo", "example-owner/example-repo")
	binding, err := syncfixture.SingleIssueSyncBinding(t.Context(), f.Env.DB, f.ProjectID)
	require.NoError(t, err)
	at := time.Now().UTC().Truncate(time.Millisecond)
	_, _, err = f.Env.DB.ClaimIssueSyncBinding(t.Context(), binding.ID, "github", at, at.Add(-time.Hour))
	require.NoError(t, err)
	_, err = f.Env.DB.RecordIssueSyncSuccess(t.Context(), db.IssueSyncSuccessParams{BindingID: binding.ID, StartedAt: at, At: at, CursorAt: at, LastCreated: 12, LastComments: 34})
	require.NoError(t, err)
	later := at.Add(time.Minute)
	_, _, err = f.Env.DB.ClaimIssueSyncBinding(t.Context(), binding.ID, "github", later, at.Add(-time.Hour))
	require.NoError(t, err)
	_, err = f.Env.DB.RecordIssueSyncError(t.Context(), db.IssueSyncErrorParams{BindingID: binding.ID, StartedAt: later, At: later, Error: "upstream failed"})
	require.NoError(t, err)
	human := realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "status")
	assert.Contains(t, human, "Last successful run:")
	assert.Contains(t, human, "created=12")
	assert.Contains(t, human, "comments=34")
	assert.Contains(t, human, "upstream failed")
	agent := realdaemon.RunCLI(t, f.Env, f.Dir, "--agent", "sync", "github", "status")
	assert.Contains(t, agent, "last_success_at=")
	assert.Contains(t, agent, "last_created=12")
	assert.Contains(t, agent, "last_comments=34")
}

func TestGitHubTitlePrefixReenablePresence(t *testing.T) {
	f := realdaemon.NewGitHubSyncCLIFixture(t)
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{nil, true}, {[]string{"--title-prefix=false"}, false}, {nil, false}, {[]string{"--title-prefix=true"}, true},
	} {
		realdaemon.RunCLI(t, f.Env, f.Dir, append([]string{"sync", "github", "enable", "--repo", "example-owner/example-repo"}, tc.args...)...)
		b, err := syncfixture.SingleIssueSyncBinding(t.Context(), f.Env.DB, f.ProjectID)
		require.NoError(t, err)
		c, err := githubsync.DecodeConfig(b.Config)
		require.NoError(t, err)
		require.Equal(t, tc.want, c.UseTitlePrefix())
	}
}

func TestGitHubTitlePrefixStatus(t *testing.T) {
	for _, mode := range []string{"human", "agent"} {
		for _, choice := range []string{"legacy", "true", "false"} {
			t.Run(mode+"/"+choice, func(t *testing.T) {
				f := realdaemon.NewGitHubSyncCLIFixture(t)
				realdaemon.RunCLI(t, f.Env, f.Dir, "sync", "github", "enable", "--repo", "example-owner/example-repo", "--title-prefix="+fmt.Sprint(choice != "false"))
				if choice == "legacy" {
					binding, err := syncfixture.SingleIssueSyncBinding(t.Context(), f.Env.DB, f.ProjectID)
					require.NoError(t, err)
					var fields map[string]any
					require.NoError(t, json.Unmarshal(binding.Config, &fields))
					delete(fields, "title_prefix")
					raw, err := json.Marshal(fields)
					require.NoError(t, err)
					_, err = f.Env.DB.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: binding.ProjectID, Provider: binding.Provider, SourceKey: binding.SourceKey, RemoteID: binding.RemoteID, DisplayName: binding.DisplayName, Config: raw, IntervalSeconds: binding.IntervalSeconds})
					require.NoError(t, err)
				}
				args := []string{"sync", "github", "status"}
				label := "Title prefix: "
				if mode == "agent" {
					args = append([]string{"--agent"}, args...)
					label = "title_prefix="
				}
				out := realdaemon.RunCLI(t, f.Env, f.Dir, args...)
				require.Contains(t, out, label+fmt.Sprint(choice != "false"))
			})
		}
	}
}
