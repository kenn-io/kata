package federation

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"encoding/json/jsontext"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// A receiver predating the skipped run status must never be sent one.
func TestSkippedRunRelayPreflight(t *testing.T) {
	for _, capable := range []bool{false, true} {
		t.Run(map[bool]string{false: "old", true: "aware"}[capable], func(t *testing.T) {
			writes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					if capable {
						w.Header().Set(feddb.EventFeaturesHeader, feddb.CronRunSkippedEventFeature)
					}
					_, _ = w.Write([]byte(`{}`))
					return
				}
				writes++
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(server.Close)
			client, err := NewClient(t.Context(), server.URL, "fixture-token", clientpkg.Opts{})
			require.NoError(t, err)
			event := db.RemoteEvent{EventUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", OriginInstanceUID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", ProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAX", Type: "cron.run.observed", Actor: "worker", HLCPhysicalMS: 1, CreatedAt: time.Unix(1, 0).UTC(), Payload: jsontext.Value(`{"status":"skipped"}`)}
			event.ContentHash, err = db.EventContentHash(db.EventHashInput{UID: event.EventUID, OriginInstanceUID: event.OriginInstanceUID, ProjectUID: event.ProjectUID, Type: event.Type, Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS, CreatedAt: event.CreatedAt.Format(db.EventTimestampFormat), Payload: event.Payload})
			require.NoError(t, err)
			body, err := feddb.EncodeRelaySourceEvent(event)
			require.NoError(t, err)
			envelope, err := feddb.SealRelayEnvelope(db.RelayEnvelope{
				Version: 1, BindingUID: "01HZNQ7VFPK1XGD8R5MABCD4EA", ProjectUID: event.ProjectUID,
				AuthorityUID: "01HZNQ7VFPK1XGD8R5MABCD4EC", SenderInstanceUID: event.OriginInstanceUID,
				ReceiverInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EE", Epoch: 1, Sequence: 1,
				Stream: db.RelayStreamEvent, Path: []string{event.OriginInstanceUID},
				SourceUID: event.EventUID, SourceHash: event.ContentHash, Body: body,
			})
			require.NoError(t, err)
			_, err = client.AcceptRelayDeliveries(t.Context(), 42, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{envelope}})
			if capable {
				require.NoError(t, err)
				assert.Equal(t, 1, writes)
			} else {
				require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
				assert.Zero(t, writes)
			}
		})
	}
}
