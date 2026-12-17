package daemon_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// Both status routes carry the stored replay horizon for hub and direct spoke
// bindings, keep it for a disabled spoke, and omit it for relay spokes.
func TestFederationStatusReportsStoredReplayHorizon(t *testing.T) {
	credentials := newReplicaCredentialStore()
	env := testenv.New(t, func(cfg *daemon.ServerConfig) { cfg.FederationCredentials = credentials })
	ctx := t.Context()

	spoke, err := env.DB.CreateProject(ctx, "spoke-direct")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: spoke.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:7373",
		HubProjectID: 42, HubProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4H1",
		ReplayHorizonEventID: 9001, PullCursorEventID: 9005, Actor: "tester", Enabled: true,
	})
	require.NoError(t, err)

	disabled, err := env.DB.CreateProject(ctx, "spoke-disabled")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: disabled.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:7373",
		HubProjectID: 43, HubProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4H2",
		ReplayHorizonEventID: 7001, Actor: "tester", Enabled: false,
	})
	require.NoError(t, err)

	hub, err := env.DB.CreateProject(ctx, "hub-local")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: hub.ID, Role: db.FederationRoleHub, HubProjectUID: hub.UID,
		ReplayHorizonEventID: 501, Enabled: true,
	})
	require.NoError(t, err)

	relay, err := env.DB.CreateProject(ctx, "spoke-relay")
	require.NoError(t, err)
	enableTestRelayBoundary(t, env, relay)
	relayBinding, err := env.DB.FederationBindingByProject(ctx, relay.ID)
	require.NoError(t, err)
	relayBinding.ReplayHorizonEventID = 3001
	relayBinding, err = env.DB.UpsertFederationBinding(ctx, relayBinding)
	require.NoError(t, err)
	require.NotNil(t, relayBinding.RelayConfig)
	require.Equal(t, int64(3001), relayBinding.ReplayHorizonEventID)

	statuses := func(path string) map[string]map[string]any {
		var body struct {
			Statuses []map[string]any `json:"statuses"`
		}
		envGetJSON(t, env, path, &body)
		out := make(map[string]map[string]any, len(body.Statuses))
		for _, entry := range body.Statuses {
			out[entry["project_name"].(string)] = entry
		}
		return out
	}
	global := statuses("/api/v1/federation/status")
	require.Len(t, global, 4)
	assert.EqualValues(t, 9001, global[spoke.Name]["replay_horizon_event_id"])
	assert.EqualValues(t, 7001, global[disabled.Name]["replay_horizon_event_id"])
	assert.EqualValues(t, 501, global[hub.Name]["replay_horizon_event_id"])
	assert.NotContains(t, global[relay.Name], "replay_horizon_event_id", "a relay spoke does not replay from the stored horizon")

	scoped := statuses(projectPath(spoke.ID) + "/federation/status?compact=true&omit_errors=true")
	require.Len(t, scoped, 1)
	assert.EqualValues(t, 9001, scoped[spoke.Name]["replay_horizon_event_id"])
}
