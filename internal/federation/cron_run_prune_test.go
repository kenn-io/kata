package federation_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/uid"
)

// Contract: an HTTP prune commits without appending a new direct baseline.
// A direct spoke refreshes the baseline lazily and rebuilds from retained runs.
func TestCronPruneDirectSpokeReset(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, push := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/push=%t", backend, push), func(t *testing.T) {
				ctx := t.Context()
				hub, spoke := nativeStore(t, backend), nativeStore(t, backend)
				httpHub := nativeHTTP(t, hub)
				project, err := hub.CreateProject(ctx, "hub-project")
				require.NoError(t, err)
				job, _ := nativeJob(t, hub, project)
				for i := range 3 {
					dbtest.ObserveAgedCronRun(t, hub, project, job, "worker", time.Now().Add(-72*time.Hour+time.Duration(i)*time.Second).UTC())
				}
				rootBinding, err := hub.EnableProjectFederation(ctx, project.ID, "worker")
				require.NoError(t, err)
				capabilities := "pull"
				if push {
					capabilities = "pull,push"
				}
				grant, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
					ProjectID:        &project.ID,
					SpokeInstanceUID: spoke.InstanceUID(),
					Capabilities:     capabilities,
					Actor:            "worker",
				})
				require.NoError(t, err)
				replica, err := spoke.CreateProjectWithUID(ctx, "spoke-project", project.UID)
				require.NoError(t, err)
				binding, err := spoke.UpsertFederationBinding(ctx, db.FederationBinding{
					ProjectID:            replica.ID,
					Role:                 db.FederationRoleSpoke,
					HubURL:               httpHub.URL,
					HubProjectID:         project.ID,
					HubProjectUID:        project.UID,
					ReplayHorizonEventID: rootBinding.ReplayHorizonEventID,
					Enabled:              true,
					PushEnabled:          push,
					Actor:                "worker",
				})
				require.NoError(t, err)
				credential := config.FederationCredential{HubURL: httpHub.URL, HubProjectID: project.ID, Token: grant.Token}
				require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, credential))
				runs, err := spoke.ListCronRuns(ctx, db.CronRunList{ProjectID: replica.ID})
				require.NoError(t, err)
				require.Len(t, runs, 3)

				body, err := json.Marshal(map[string]any{
					"actor":   "worker",
					"before":  time.Now().Add(-48 * time.Hour).UTC(),
					"keep":    1,
					"dry_run": false,
				})
				require.NoError(t, err)
				path := fmt.Sprintf("%s/api/v1/projects/%d/cron/runs/actions/prune", httpHub.URL, project.ID)
				request, err := http.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body))
				require.NoError(t, err)
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("X-Kata-Confirm", "PRUNE hub-project cron runs")
				response, err := httpHub.Client().Do(request)
				require.NoError(t, err)
				defer func() { _ = response.Body.Close() }()
				raw, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, response.StatusCode, string(raw))

				var pruned db.CronRunPruneResult
				require.NoError(t, json.Unmarshal(raw, &pruned))
				require.Equal(t, 2, pruned.Pruned)
				require.Equal(t, 1, pruned.Retained)
				require.True(t, pruned.ReplicasWillRebuild)

				beforeRecovery, err := hub.FederationBindingByProject(ctx, project.ID)
				require.NoError(t, err)
				require.Equal(t, rootBinding.ReplayHorizonEventID, beforeRecovery.ReplayHorizonEventID, "prune must leave baseline refresh to the recovery read")

				binding, err = spoke.FederationBindingByProject(ctx, replica.ID)
				require.NoError(t, err)
				require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, credential))

				afterRecovery, err := hub.FederationBindingByProject(ctx, project.ID)
				require.NoError(t, err)
				require.Greater(t, afterRecovery.ReplayHorizonEventID, beforeRecovery.ReplayHorizonEventID)

				got, err := spoke.ListCronRuns(ctx, db.CronRunList{ProjectID: replica.ID})
				require.NoError(t, err)
				want, err := hub.ListCronRuns(ctx, db.CronRunList{ProjectID: project.ID})
				require.NoError(t, err)
				require.Len(t, got, 1)
				require.Equal(t, want[0].UID, got[0].UID)
			})
		}
	}
}

// Contract: when a writable spoke loses a push acknowledgment, hub pruning
// retains the pruned observation event hash so the spoke's retry before
// receiving the reset is acknowledged as a duplicate instead of recreating the
// pruned run, while brand-new run observations still push normally.
func TestCronPruneDirectSpokeLostAckRetry(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, spoke := nativeStore(t, backend), nativeStore(t, backend)
			httpHub := nativeHTTP(t, hub)
			project, err := hub.CreateProject(ctx, "hub-project")
			require.NoError(t, err)
			job, _ := nativeJob(t, hub, project)
			rKeep := dbtest.ObserveAgedCronRun(t, hub, project, job, "worker", time.Now().Add(-49*time.Hour).UTC())
			rootBinding, err := hub.EnableProjectFederation(ctx, project.ID, "worker")
			require.NoError(t, err)
			grant, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
				ProjectID:        &project.ID,
				SpokeInstanceUID: spoke.InstanceUID(),
				Capabilities:     "pull,push",
				Actor:            "worker",
			})
			require.NoError(t, err)
			replica, err := spoke.CreateProjectWithUID(ctx, "spoke-project", project.UID)
			require.NoError(t, err)
			binding, err := spoke.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID:            replica.ID,
				Role:                 db.FederationRoleSpoke,
				HubURL:               httpHub.URL,
				HubProjectID:         project.ID,
				HubProjectUID:        project.UID,
				ReplayHorizonEventID: rootBinding.ReplayHorizonEventID,
				Enabled:              true,
				PushEnabled:          true,
				Actor:                "worker",
			})
			require.NoError(t, err)
			credential := config.FederationCredential{HubURL: httpHub.URL, HubProjectID: project.ID, Token: grant.Token}
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, credential))

			binding, err = spoke.FederationBindingByProject(ctx, replica.ID)
			require.NoError(t, err)
			pushCursorBefore := binding.PushCursorEventID

			// Spoke observes an older run and pushes it to the hub.
			spokeJob, err := spoke.CronJob(ctx, replica.ID, job.UID)
			require.NoError(t, err)
			dbtest.ObserveAgedCronRun(t, spoke, replica, spokeJob, "worker", time.Now().Add(-72*time.Hour).UTC())
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, credential))
			hubRuns, err := hub.ListCronRuns(ctx, db.CronRunList{ProjectID: project.ID})
			require.NoError(t, err)
			require.Len(t, hubRuns, 2)

			// Simulate a lost push acknowledgment so the spoke will retry pushing
			// the pruned observation event before pulling the reset.
			q := spoke.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			_, err = q.ExecContext(ctx, `UPDATE federation_bindings SET push_cursor_event_id=$1 WHERE project_id=$2`, pushCursorBefore, replica.ID)
			require.NoError(t, err)

			// Hub prunes the older spoke-authored run, retaining only rKeep.
			pruned, err := hub.PruneCronRuns(ctx, db.PruneCronRuns{
				ProjectID: project.ID,
				Actor:     "worker",
				Before:    time.Now().Add(-48 * time.Hour).UTC(),
				Keep:      1,
				DryRun:    false,
			})
			require.NoError(t, err)
			require.Equal(t, 1, pruned.Pruned)
			require.Equal(t, 1, pruned.Retained)

			// Spoke retries pushing the unacknowledged event and then pulls the reset.
			binding, err = spoke.FederationBindingByProject(ctx, replica.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, credential))

			hubRuns, err = hub.ListCronRuns(ctx, db.CronRunList{ProjectID: project.ID})
			require.NoError(t, err)
			require.Len(t, hubRuns, 1)
			require.Equal(t, rKeep.UID, hubRuns[0].UID)

			spokeRuns, err := spoke.ListCronRuns(ctx, db.CronRunList{ProjectID: replica.ID})
			require.NoError(t, err)
			require.Len(t, spokeRuns, 1)
			require.Equal(t, rKeep.UID, spokeRuns[0].UID)

			// A genuinely new run authored on the spoke still pushes cleanly.
			freshUID, err := uid.New()
			require.NoError(t, err)
			_, err = spoke.ObserveCronRun(ctx, db.ObserveCronRun{
				ProjectID:          replica.ID,
				UID:                freshUID,
				Actor:              "worker",
				JobUID:             &spokeJob.UID,
				DefinitionEventUID: &spokeJob.DefinitionEventUID,
				Status:             "succeeded",
				Summary:            cron.Summary{Version: 1},
			})
			require.NoError(t, err)
			binding, err = spoke.FederationBindingByProject(ctx, replica.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, credential))

			hubRuns, err = hub.ListCronRuns(ctx, db.CronRunList{ProjectID: project.ID})
			require.NoError(t, err)
			require.Len(t, hubRuns, 2)
			require.ElementsMatch(t, []string{rKeep.UID, freshUID}, []string{hubRuns[0].UID, hubRuns[1].UID})
		})
	}
}
