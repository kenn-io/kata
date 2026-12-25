package federation

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/uid"
)

// A spoke holding a skipped run waits for a hub that predates the status:
// the push cursor stays put and the run reaches the hub after its upgrade.
func TestSyncFederationPushSkippedRunAwaitsHubUpgrade(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, projects := newMoveDeliveryHub(t, "hub-project")
			job, _, err := hub.DB.PutCronJob(ctx, db.PutCronJob{ProjectID: projects[0].ID, Name: "Review", Actor: "worker", Definition: cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Review"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip"}})
			require.NoError(t, err)
			spoke := newPushHeldSpoke(t, hub, projects[0], backend)
			var upgraded atomic.Bool
			spoke.bindThrough(t, hub.URL, func(resp *http.Response) error {
				if !upgraded.Load() && strings.HasSuffix(resp.Request.URL.Path, "/federation/metadata") {
					resp.Header.Set(feddb.EventFeaturesHeader, strings.ReplaceAll(feddb.SupportedEventFeatures, ","+feddb.CronRunSkippedEventFeature, ""))
				}
				return nil
			}, func(w http.ResponseWriter, r *http.Request, next http.Handler) { next.ServeHTTP(w, r) })
			require.NoError(t, spoke.sync(t))
			mirrored, err := spoke.store.CronJob(ctx, spoke.project.ID, job.UID)
			require.NoError(t, err)
			before, err := spoke.store.FederationBindingByProject(ctx, spoke.project.ID)
			require.NoError(t, err)

			runUID, err := uid.New()
			require.NoError(t, err)
			decided := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
			_, err = spoke.store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: spoke.project.ID, UID: runUID, JobUID: &mirrored.UID, DefinitionEventUID: &mirrored.DefinitionEventUID, Actor: "worker", Status: "skipped", Summary: cron.Summary{Version: 1, Message: "reason: overlap"}, EndedAt: &decided})
			require.NoError(t, err)

			err = spoke.sync(t)
			require.ErrorIs(t, err, errFederationPushAwaitsHubUpgrade)
			require.ErrorContains(t, err, feddb.CronRunSkippedEventFeature)
			after, err := spoke.store.FederationBindingByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.Equal(t, before.PushCursorEventID, after.PushCursorEventID)
			_, err = hub.DB.CronRun(ctx, projects[0].ID, runUID)
			require.ErrorIs(t, err, db.ErrNotFound)

			upgraded.Store(true)
			require.NoError(t, spoke.sync(t))
			onHub, err := hub.DB.CronRun(ctx, projects[0].ID, runUID)
			require.NoError(t, err)
			require.Equal(t, "skipped", onHub.Status)
		})
	}
}
