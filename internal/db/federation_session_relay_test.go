package db_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

func TestRelaySessionFeatureBoundaries(t *testing.T) {
	event := db.RemoteEvent{EventUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", OriginInstanceUID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", ProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAX", Actor: "worker", CreatedAt: time.Unix(1, 0).UTC(), HLCPhysicalMS: 1, Type: "cron.run.observed", Payload: jsontext.Value(`{"summary":{"sessions_incomplete":true}}`)}
	hash, err := db.EventContentHash(db.EventHashInput{UID: event.EventUID, OriginInstanceUID: event.OriginInstanceUID, ProjectUID: event.ProjectUID, Type: event.Type, Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS, CreatedAt: event.CreatedAt.Format(db.EventTimestampFormat), Payload: event.Payload})
	require.NoError(t, err)
	event.ContentHash = hash
	body, err := db.EncodeRelaySourceEvent(event)
	require.NoError(t, err)
	batch := db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{{Body: body}}}
	required, err := db.RelayBatchRequiredFeatures(batch)
	require.NoError(t, err)
	require.Equal(t, db.CronRunSessionsEventFeature, required)
	batch.Stream = db.RelayStreamReceipt
	required, err = db.RelayBatchRequiredFeatures(batch)
	require.NoError(t, err)
	require.Empty(t, required)
	section, err := json.Marshal([][]byte{body})
	require.NoError(t, err)
	required, err = db.RelayResetRequiredFeatures(db.RootResetSnapshot{Events: section})
	require.NoError(t, err)
	require.Equal(t, db.CronRunSessionsEventFeature, required)
	required, err = db.RelayResetRequiredFeatures(db.RootResetSnapshot{Entities: section})
	require.NoError(t, err)
	require.Equal(t, db.CronRunSessionsEventFeature, required)
	count, err := feddb.AuthorizeRelayReleasePrefix(db.WithRelayPeerEventFeatures(t.Context(), db.CronEventFeature), nil, nil, "", []db.RemoteEvent{event})
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.Zero(t, count)
	count, err = feddb.AuthorizeRelayReleasePrefix(db.WithRelayPeerEventFeatures(t.Context(), db.SupportedEventFeatures), nil, nil, "", []db.RemoteEvent{event})
	require.NoError(t, err)
	require.Equal(t, 1, count)
	count, err = feddb.AuthorizeRelayReleasePrefix(t.Context(), nil, nil, "", []db.RemoteEvent{event})
	require.NoError(t, err)
	require.Equal(t, 1, count)
}
