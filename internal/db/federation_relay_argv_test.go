package db_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// Relay offers, pushes and reset checkpoints name the reserved argv format, so
// a hop that did not advertise it never receives an argv workflow revision.
func TestRelayArgvWorkflowFeature(t *testing.T) {
	event := db.RemoteEvent{EventUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", OriginInstanceUID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", ProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAX", Actor: "worker", CreatedAt: time.Unix(1, 0).UTC(), HLCPhysicalMS: 1, Type: "cron.workflow.updated", Payload: jsontext.Value(`{"definition":{"version":1,"steps":[{"key":"literal","kind":"argv","argv":["printf","%s",""]}]}}`)}
	hash, err := db.EventContentHash(db.EventHashInput{UID: event.EventUID, OriginInstanceUID: event.OriginInstanceUID, ProjectUID: event.ProjectUID, Type: event.Type, Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS, CreatedAt: event.CreatedAt.Format(db.EventTimestampFormat), Payload: event.Payload})
	require.NoError(t, err)
	event.ContentHash = hash
	body, err := db.EncodeRelaySourceEvent(event)
	require.NoError(t, err)
	required, err := db.RelayBatchRequiredFeatures(db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{{Body: body}}})
	require.NoError(t, err)
	require.Equal(t, db.CronWorkflowArgvEventFeature, required)
	section, err := json.Marshal([][]byte{body})
	require.NoError(t, err)
	required, err = db.RelayResetRequiredFeatures(db.RootResetSnapshot{Events: section})
	require.NoError(t, err)
	require.Equal(t, db.CronWorkflowArgvEventFeature, required)
}
