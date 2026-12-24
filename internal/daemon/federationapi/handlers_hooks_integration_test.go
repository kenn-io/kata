package federationapi_test

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

func TestFederationReplicaDeliversCreatedEventWhenCredentialWriteFails(t *testing.T) {
	database := daemontest.OpenTestDB(t)
	credentials := daemontest.NewReplicaCredentialStore()
	credentials.StoreErr = errors.New("forced credential write failure")
	sink := &daemontest.RecordingSink{}
	broadcaster := httpd.NewEventBroadcaster()
	subscription := broadcaster.Subscribe(httpd.SubFilter{})
	defer subscription.Unsub()
	server := daemontest.StartTestServer(t, httpd.Config{
		DB: database.Db, StartedAt: database.Now, FederationCredentials: credentials,
		Hooks: sink, Broadcaster: broadcaster,
	})

	response, body := daemontest.PostJSON(t, server, "/api/v1/federation/replicas", map[string]any{
		"hub_url": "https://hub.example", "hub_project_id": 42,
		"hub_project_uid": daemontest.ReplicaHubProjectUID, "project_name": "example-project",
		"replay_horizon_event_id": 9, "actor": "user-a", "token": "example-token",
		"capabilities": "pull", "push_enabled": false,
	})
	require.Equal(t, http.StatusInternalServerError, response.StatusCode, string(body))

	msg := daemontest.ReceiveMsg(t, subscription.Ch, time.Second, "replica create before credential failure")
	require.Equal(t, httpd.StreamKindEvent, msg.Kind)
	require.NotNil(t, msg.Event)
	assert.Equal(t, "project.created", msg.Event.Type)
	assert.Equal(t, "user-a", msg.Event.Actor)
	captured := sink.Snapshot()
	require.Len(t, captured, 1)
	assert.Equal(t, *msg.Event, captured[0])

	project, err := database.Db.ProjectByUID(t.Context(), daemontest.ReplicaHubProjectUID)
	require.NoError(t, err)
	persisted, err := database.Db.EventsAfter(t.Context(), db.EventsAfterParams{
		ProjectID: project.ID, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, persisted, 1)
	assert.Equal(t, *msg.Event, persisted[0])
}
