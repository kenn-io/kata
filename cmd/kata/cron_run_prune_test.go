package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronRunPruneHumanReportsBatchWindowAndReplicaReset(t *testing.T) {
	id := "01K00000000000000000000001"
	at := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	var out bytes.Buffer
	err := renderCronRunPrune(&out, db.CronRunPruneResult{Pruned: 1, EventsDeleted: 2, More: true, ResetAfterEventID: 42,
		Groups: []db.CronRunPruneGroup{{JobUID: &id, Name: "Inspect", Counts: map[string]int{"failed": 1}, OldestCreatedAt: at, NewestCreatedAt: at.Add(time.Hour)}}, SkippedGroups: []db.CronRunPruneSkippedGroup{{Kind: "job", UID: id, Reason: "key occupied"}}})
	require.NoError(t, err)
	require.Contains(t, out.String(), "2026-08-01T00:00:00Z")
	require.Contains(t, out.String(), "2026-08-01T01:00:00Z")
	require.Contains(t, out.String(), "Replicas will rebuild.")
	require.Contains(t, out.String(), "more: true")
	require.Contains(t, out.String(), "key occupied")
}

func TestCronPruneOlderThan(t *testing.T) {
	// Check prune's accepted duration range and whole-day input rules.
	for value, expected := range map[string]time.Duration{"30d": 720 * time.Hour, "24h": 24 * time.Hour, "25h30m": 25*time.Hour + 30*time.Minute, "1d": 24 * time.Hour} {
		d, err := parseCronPruneAge(value)
		require.NoError(t, err)
		require.Equal(t, expected, d)
	}
	for _, value := range []string{"", "0d", "-1d", "1.5d", "1h2d", "2026-05-01T00:00:00Z", "23h", "abc"} {
		_, err := parseCronPruneAge(value)
		require.Error(t, err, value)
	}
}

func TestCronRunPruneCLIPreviewAndConfirmation(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "operator")
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	out, _, err := executeCronCLI(t, env.URL, strings.NewReader(""), "run", "prune", "--older-than", "30d")
	require.NoError(t, err)
	var preview db.CronRunPruneResult
	require.NoError(t, json.Unmarshal([]byte(out), &preview))
	require.True(t, preview.DryRun)
	require.Equal(t, 10, preview.Keep)
	require.Zero(t, preview.ResetAfterEventID)
	_, _, err = executeCronCLI(t, env.URL, strings.NewReader(""), "run", "prune", "--older-than", "30d", "--force")
	require.ErrorContains(t, err, "--confirm")
	out, _, err = executeCronCLI(t, env.URL, strings.NewReader(""), "run", "prune", "--older-than", "30d", "--force", "--confirm", "PRUNE spoke-project cron runs")
	require.NoError(t, err)
	var confirmed db.CronRunPruneResult
	require.NoError(t, json.Unmarshal([]byte(out), &confirmed))
	require.False(t, confirmed.DryRun)
}

func TestCronRunPruneQuietReportsCommittedBatchOnRefreshFailure(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "operator")
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	upstream, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	prunePath := fmt.Sprintf("/api/v1/projects/%d/cron/runs/actions/prune", project.ID)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != prunePath {
			proxy.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"pruned":2,"events_deleted":3,"baseline_refresh":"failed","baseline_refresh_message":"snapshot unavailable"}`)
	}))
	t.Cleanup(server.Close)
	out, diagnostic, err := executeCronCLI(t, server.URL, nil, "run", "prune", "--json=false", "--quiet", "--older-than", "30d", "--force", "--confirm", "PRUNE spoke-project cron runs")
	require.NoError(t, err)
	require.Empty(t, out)
	require.Contains(t, diagnostic, "Pruned 2 runs")
	require.Contains(t, diagnostic, "snapshot unavailable")
	require.Contains(t, diagnostic, "Preview before")
}

func TestCronRunExplicitEmptyFilters(t *testing.T) {
	for _, command := range []string{"prune", "counts"} {
		for _, flag := range []string{"--job", "--workflow"} {
			t.Run(command+flag, func(t *testing.T) {
				args := []string{"run", command, flag, ""}
				if command == "prune" {
					args = append(args, "--older-than", "90d", "--force", "--confirm", "PRUNE spoke-project cron runs")
				}
				_, _, err := executeCronCLI(t, "http://127.0.0.1:0", nil, args...)
				require.ErrorContains(t, err, "cron identity must be a 26-character ULID")
			})
		}
	}
}
