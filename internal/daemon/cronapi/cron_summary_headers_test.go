package cronapi_test

import (
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/uid"
)

// The federation design promises that X-Kata-Required-Event-Features reports a
// project's exact requirements on metadata reads, event polls (including the
// no-change fast path) and ingest negotiation, and that peers missing a
// required feature receive 409 before any state changes.
func TestCronSummaryRequiredFeatureHeadersAreExact(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub-project")
	job, _, err := env.DB.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Actor: "operator", Name: "Review", Definition: daemontest.CronHTTPDefinition(t)})
	require.NoError(t, err)
	observe := func(summary cron.Summary) {
		t.Helper()
		id, err := uid.New()
		require.NoError(t, err)
		_, err = env.DB.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: id, Actor: "operator", JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Status: "failed", Summary: summary})
		require.NoError(t, err)
	}
	observe(cron.Summary{Version: 1, Message: "reason: timeout"})
	enrollment, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: daemontest.FederationTestSpokeUID, ProjectID: &project.ID, Capabilities: "pull,push", Actor: "tester",
	})
	require.NoError(t, err)

	type request struct {
		name, method, path string
		body               any
	}
	requests := func() []request {
		newest, err := env.DB.MaxEventID(ctx)
		require.NoError(t, err)
		return []request{
			{"metadata", http.MethodGet, daemontest.ProjectPath(project.ID) + "/federation/metadata", nil},
			{"poll", http.MethodGet, daemontest.ProjectPath(project.ID) + "/federation/events?after_id=0&limit=100", nil},
			{"no-change poll", http.MethodGet, fmt.Sprintf("%s/federation/events?after_id=%d&limit=100", daemontest.ProjectPath(project.ID), newest), nil},
			{"ingest negotiation", http.MethodPost, daemontest.ProjectPath(project.ID) + "/federation/events:ingest", daemontest.FederationIngestBody()},
		}
	}
	peers := []struct{ name, features string }{
		{"no feature header", ""},
		{"cron_v1", db.CronEventFeature},
		{"cron_v1 and moves", feddb.MergeEventFeatures(db.CronEventFeature, db.IssueMoveEventFeature)},
		{"current", feddb.SupportedEventFeatures},
	}
	// refused lists the peers each history must refuse; every other peer reads
	// the exact requirement.
	check := func(t *testing.T, required string, refused ...string) {
		t.Helper()
		for _, r := range requests() {
			for _, peer := range peers {
				t.Run(r.name+"/"+peer.name, func(t *testing.T) {
					headers := daemontest.Bearer(enrollment.Token)
					if peer.features != "" {
						headers[feddb.EventFeaturesHeader] = peer.features
					}
					before, err := env.DB.MaxEventID(ctx)
					require.NoError(t, err)
					resp, raw := daemontest.EnvDoRaw(t, env, r.method, r.path, r.body, headers)
					after, err := env.DB.MaxEventID(ctx)
					require.NoError(t, err)
					require.Equal(t, before, after, "negotiation must not write events")
					if slices.Contains(refused, peer.name) {
						require.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
						require.Contains(t, string(raw), "unsupported_event_features")
						require.NotContains(t, string(raw), "agent_quota", "refusal must not disclose structured evidence")
						return
					}
					require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
					require.Equal(t, required, resp.Header.Get(feddb.RequiredEventFeaturesHeader))
				})
			}
		}
	}

	t.Run("v1 history", func(t *testing.T) { check(t, db.CronEventFeature, "no feature header") })
	observe(cron.Summary{Version: 1, Reason: "agent_quota"})
	t.Run("structured history", func(t *testing.T) {
		check(t, feddb.MergeEventFeatures(feddb.CronRunSummaryV2Feature, db.CronEventFeature), "no feature header", "cron_v1", "cron_v1 and moves")
	})
}
