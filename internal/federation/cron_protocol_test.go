package federation_test

import (
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federation"
)

func TestCronClientRejectsUnknownRequirementsBeforeReset(t *testing.T) {
	for _, required := range []string{"future_v2", "cron_notify_children_v1"} {
		t.Run(required, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, feddb.SupportedEventFeatures, r.Header.Get(feddb.EventFeaturesHeader))
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Kata-Required-Event-Features", required)
				_, _ = w.Write([]byte(`{"reset_required":true,"reset_after_id":90,"next_after_id":90,"events":[]}`))
			}))
			t.Cleanup(server.Close)
			client, err := federation.NewClient(t.Context(), server.URL, "token", clientpkg.Opts{})
			require.NoError(t, err)
			body, err := client.PollProjectEvents(t.Context(), 1, 0, 100)
			require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
			require.False(t, body.ResetRequired)
			require.Zero(t, body.NextAfterID)
		})
	}
}

func TestCronClientDoesNotAssumeFutureEventsAreLegacy(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"accepted":1,"duplicates":0,"push_cursor_event_id":1}`))
	}))
	t.Cleanup(server.Close)
	client, err := federation.NewClient(t.Context(), server.URL, "", clientpkg.Opts{})
	require.NoError(t, err)
	_, err = client.IngestProjectEvents(t.Context(), 1, []api.FederationIngestEventEnvelope{{Type: "project.future_feature"}})
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.Zero(t, requests, "future events require an explicit wire mapping before publication")
}

func TestCronClientRefusesPublicationToOldHub(t *testing.T) {
	var posts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			posts++
			_, _ = w.Write([]byte(`{"accepted":1,"push_cursor_event_id":10}`))
			return
		}
		_, _ = w.Write([]byte(`{"project_id":1,"project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","replay_horizon_event_id":1,"baseline_through_event_id":1}`))
	}))
	defer server.Close()
	client, err := federation.NewClient(t.Context(), server.URL, "token", clientpkg.Opts{})
	require.NoError(t, err)
	_, err = client.IngestProjectEvents(t.Context(), 1, []api.FederationIngestEventEnvelope{{EventID: 10, Type: "cron.job.created"}})
	require.Error(t, err)
	require.Zero(t, posts, "publication requires positive hub support before POST")
}

// Every required format must survive preflight, regardless of event order.
func TestPublicationRequiresEventFeatures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []api.FederationIngestEventEnvelope
	}{
		{"move first", []api.FederationIngestEventEnvelope{
			{EventID: 1, Type: "issue.moved", Payload: jsontext.Value(`{}`)},
			{EventID: 2, Type: "cron.job.created", Payload: jsontext.Value(`{}`)},
		}},
		{"cron first", []api.FederationIngestEventEnvelope{
			{EventID: 1, Type: "cron.job.created", Payload: jsontext.Value(`{}`)},
			{EventID: 2, Type: "issue.moved", Payload: jsontext.Value(`{}`)},
		}},
		{"zoned date", []api.FederationIngestEventEnvelope{
			{EventID: 1, Type: "issue.metadata_updated", Payload: jsontext.Value(`{"diff":{"scheduled_on":{"to":"2026-01-15[Europe/Paris]"}}}`)},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posts := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set(feddb.EventFeaturesHeader, db.CronEventFeature)
				if r.Method == http.MethodPost {
					posts++
					_, _ = w.Write([]byte(`{"accepted":2,"push_cursor_event_id":2}`))
					return
				}
				_, _ = w.Write([]byte(`{"project_id":1,"project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","replay_horizon_event_id":1,"baseline_through_event_id":1}`))
			}))
			t.Cleanup(server.Close)
			client, err := federation.NewClient(t.Context(), server.URL, "token", clientpkg.Opts{})
			require.NoError(t, err)
			_, err = client.IngestProjectEvents(t.Context(), 1, tc.events)
			require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
			require.Zero(t, posts)
		})
	}
}
