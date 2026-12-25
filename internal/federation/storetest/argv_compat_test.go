package storetest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federation"
)

// Exercise the real cursor-owning sender, rather than inferring persisted
// cursor safety from an empty HTTP acknowledgement or an event-table maximum.
func TestArgvCompatPushRetainsStoredCursor(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			store := nativeStore(t, backend)
			project, err := store.CreateProject(ctx, "spoke-project")
			require.NoError(t, err)
			checkpoint, err := store.MaxEventID(ctx)
			require.NoError(t, err)
			require.Positive(t, checkpoint)
			definition := cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "legacy", Kind: "command", Command: "true"}}}
			_, _, err = store.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, Name: "Legacy", Actor: "worker", Definition: definition})
			require.NoError(t, err)
			_, event, err := store.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, Name: "Imported reserved format", Actor: "worker", Definition: definition})
			require.NoError(t, err)
			var payload map[string]jsontext.Value
			require.NoError(t, json.Unmarshal([]byte(event.Payload), &payload))
			payload["definition"] = jsontext.Value(`{"version":1,"steps":[{"key":"reserved","kind":"argv"}]}`)
			raw, err := json.Marshal(payload)
			require.NoError(t, err)
			_, err = store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			}).ExecContext(ctx, `UPDATE events SET payload=$1 WHERE uid=$2`, string(raw), event.UID)
			require.NoError(t, err)
			posts := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					posts++
					_, _ = fmt.Fprintf(w, `{"accepted":2,"push_cursor_event_id":%d}`, event.ID)
					return
				}
				w.Header().Set(feddb.EventFeaturesHeader, db.CronEventFeature)
				_, _ = fmt.Fprintf(w, `{"project_id":1,"project_uid":%q,"replay_horizon_event_id":1,"baseline_through_event_id":1}`, project.UID)
			}))
			t.Cleanup(server.Close)
			binding, err := store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: server.URL, HubProjectID: 1, HubProjectUID: project.UID, ReplayHorizonEventID: checkpoint + 1, PullCursorEventID: checkpoint, PushCursorEventID: checkpoint, PushEnabled: true, Enabled: true, Actor: "worker"})
			require.NoError(t, err)
			client, err := federation.NewClient(ctx, server.URL, "fixture-token", clientpkg.Opts{})
			require.NoError(t, err)
			err = federation.PushDirectSpoke(ctx, store, binding, 1, client)
			require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
			require.Zero(t, posts)
			after, err := store.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, err)
			require.Equal(t, checkpoint, after.PushCursorEventID)
		})
	}
}
