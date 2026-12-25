package federation_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federation"
)

// Negotiate the reserved feature before sending any prefix of a mixed batch.
func TestArgvCompatLegacyPublication(t *testing.T) {
	for _, tc := range []struct {
		name, supported string
		accepted        bool
	}{
		{name: "cron only", supported: "cron_v1"},
		{name: "positive", supported: "cron_v1,cron_workflow_argv_v1", accepted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posts := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					posts++
					var body api.FederationIngestEventsRequestBody
					require.NoError(t, json.UnmarshalRead(r.Body, &body))
					require.Equal(t, 31, body.SchemaVersion)
					require.Len(t, body.Events, 2)
					require.Equal(t, feddb.SupportedEventFeatures, r.Header.Get(feddb.EventFeaturesHeader))
					_, _ = w.Write([]byte(`{"accepted":2,"push_cursor_event_id":11}`))
					return
				}
				w.Header().Set(feddb.EventFeaturesHeader, tc.supported)
				_, _ = w.Write([]byte(`{"project_id":1,"project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","replay_horizon_event_id":1,"baseline_through_event_id":1}`))
			}))
			t.Cleanup(server.Close)
			client, err := federation.NewClient(t.Context(), server.URL, "token", clientpkg.Opts{})
			require.NoError(t, err)
			events := []api.FederationIngestEventEnvelope{
				{EventID: 10, Type: "project.metadata_updated", Payload: jsontext.Value(`{}`)},
				{EventID: 11, Type: "cron.workflow.created", Payload: jsontext.Value(`{"definition":{"steps":[{"kind":"argv"}]}}`)},
			}
			ack, err := client.IngestProjectEvents(t.Context(), 1, events)
			if tc.accepted {
				require.NoError(t, err)
				require.Equal(t, 1, posts)
				require.Equal(t, int64(11), ack.PushCursorEventID)
			} else {
				require.Error(t, err)
				require.Zero(t, posts)
				require.Zero(t, ack.PushCursorEventID)
			}
		})
	}
}
