package db_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

func TestArgvRelayEnvelopeBatchAndCheckpointNegotiation(t *testing.T) {
	const argvPayload = `{"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAW","project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","name":"Literal","definition":{"version":1,"steps":[{"key":"run","kind":"argv","argv":["/usr/bin/env","","a b"]}]},"author":"worker","created_at":"2026-12-01T00:00:00Z","updated_at":"2026-12-01T00:00:00Z"}`
	summaryOnlyPeer := db.MergeEventFeatures(db.CronEventFeature, db.CronRunSummaryV2Feature, db.CronRunSessionsEventFeature, db.CronRunSkippedEventFeature, db.DocbankOriginEventFeature)

	for _, kind := range []string{"cron.workflow.created", "cron.workflow.updated", "cron.workflow.deleted", "cron.workflow.snapshot"} {
		t.Run(kind, func(t *testing.T) {
			event := db.RemoteEvent{Type: kind, Payload: jsontext.Value(argvPayload)}
			var err error
			event.ContentHash, err = db.RemoteEventContentHash(event)
			require.NoError(t, err)
			body, err := db.EncodeRelaySourceEvent(event)
			require.NoError(t, err)
			envelope := db.RelayEnvelope{Stream: db.RelayStreamEvent, Body: body}

			required, err := feddb.RelayEnvelopeRequiredFeatures(envelope)
			require.NoError(t, err)
			require.Equal(t, db.MergeEventFeatures(db.CronEventFeature, db.CronWorkflowArgvEventFeature), required)

			// A peer on pre-argv main (has summary_v2 + sessions, lacks argv) must be refused.
			require.ErrorIs(t, feddb.RequireRelayEnvelopeFeatures(db.WithRelayPeerEventFeatures(t.Context(), summaryOnlyPeer), envelope), db.ErrUnsupportedEventFeatures)
			require.NoError(t, feddb.RequireRelayEnvelopeFeatures(db.WithRelayPeerEventFeatures(t.Context(), db.SupportedEventFeatures), envelope))
			require.NoError(t, feddb.RequireRelayEnvelopeFeatures(t.Context(), envelope))

			batchRequired, err := db.RelayBatchRequiredFeatures(db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{envelope}})
			require.NoError(t, err)
			require.Equal(t, db.CronWorkflowArgvEventFeature, batchRequired)

			records, err := json.Marshal([][]byte{body})
			require.NoError(t, err)
			for _, snapshot := range []db.RootResetSnapshot{
				{Events: records, Entities: []byte(`[]`)},
				{Events: []byte(`[]`), Entities: records},
			} {
				resetRequired, err := db.RelayResetRequiredFeatures(snapshot)
				require.NoError(t, err)
				require.Equal(t, db.CronWorkflowArgvEventFeature, resetRequired)

				require.ErrorIs(t, db.RequireRelayCheckpointFeatures(db.WithRelayPeerEventFeatures(t.Context(), summaryOnlyPeer), snapshot), db.ErrUnsupportedEventFeatures)
				require.NoError(t, db.RequireRelayCheckpointFeatures(db.WithRelayPeerEventFeatures(t.Context(), db.SupportedEventFeatures), snapshot))
				require.NoError(t, feddb.RequireRepresentableCheckpoint(snapshot))
			}
		})
	}
}

func TestRequireRepresentableCheckpointRejectsHeldWorkflow(t *testing.T) {
	const heldPayload = `{"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAW","project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","name":"Held","definition":{"version":1,"steps":[{"key":"legacy","kind":"argv"}]},"author":"worker","created_at":"2026-12-01T00:00:00Z","updated_at":"2026-12-01T00:00:00Z"}`
	event := db.RemoteEvent{EventUID: "01ARZ3NDEKTSV4RRFFQ69G5FB1", Type: "cron.workflow.created", Payload: jsontext.Value(heldPayload)}
	var err error
	event.ContentHash, err = db.RemoteEventContentHash(event)
	require.NoError(t, err)
	body, err := db.EncodeRelaySourceEvent(event)
	require.NoError(t, err)
	records, err := json.Marshal([][]byte{body})
	require.NoError(t, err)

	for _, snapshot := range []db.RootResetSnapshot{
		{Events: records, Entities: []byte(`[]`)},
		{Events: []byte(`[]`), Entities: records},
	} {
		require.ErrorIs(t, feddb.RequireRepresentableCheckpoint(snapshot), db.ErrFederationIngestValidation)
	}
}
