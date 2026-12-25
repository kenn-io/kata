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
	summaryOnlyPeer := feddb.MergeEventFeatures(db.CronEventFeature, feddb.CronRunSummaryV2Feature, feddb.CronRunSessionsEventFeature, feddb.CronRunSkippedEventFeature, feddb.DocbankOriginEventFeature)

	for _, kind := range []string{"cron.workflow.created", "cron.workflow.updated", "cron.workflow.deleted", "cron.workflow.snapshot"} {
		t.Run(kind, func(t *testing.T) {
			event := db.RemoteEvent{Type: kind, Payload: jsontext.Value(argvPayload)}
			var err error
			event.ContentHash, err = db.RemoteEventContentHash(event)
			require.NoError(t, err)
			body, err := feddb.EncodeRelaySourceEvent(event)
			require.NoError(t, err)
			envelope := db.RelayEnvelope{Stream: db.RelayStreamEvent, Body: body}

			required, err := feddb.RelayEnvelopeRequiredFeatures(envelope)
			require.NoError(t, err)
			require.Equal(t, feddb.MergeEventFeatures(db.CronEventFeature, feddb.CronWorkflowArgvEventFeature), required)

			// A peer on pre-argv main (has summary_v2 + sessions, lacks argv) must be refused.
			require.ErrorIs(t, feddb.RequireRelayEnvelopeFeatures(feddb.WithRelayPeerEventFeatures(t.Context(), summaryOnlyPeer), envelope), db.ErrUnsupportedEventFeatures)
			require.NoError(t, feddb.RequireRelayEnvelopeFeatures(feddb.WithRelayPeerEventFeatures(t.Context(), feddb.SupportedEventFeatures), envelope))
			require.NoError(t, feddb.RequireRelayEnvelopeFeatures(t.Context(), envelope))

			batchRequired, err := feddb.RelayBatchRequiredFeatures(db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{envelope}})
			require.NoError(t, err)
			require.Equal(t, feddb.CronWorkflowArgvEventFeature, batchRequired)

			records, err := json.Marshal([][]byte{body})
			require.NoError(t, err)
			for _, snapshot := range []db.RootResetSnapshot{
				{Events: records, Entities: []byte(`[]`)},
				{Events: []byte(`[]`), Entities: records},
			} {
				resetRequired, err := feddb.RelayResetRequiredFeatures(snapshot)
				require.NoError(t, err)
				require.Equal(t, feddb.CronWorkflowArgvEventFeature, resetRequired)

				require.ErrorIs(t, feddb.RequireRelayCheckpointFeatures(feddb.WithRelayPeerEventFeatures(t.Context(), summaryOnlyPeer), snapshot), db.ErrUnsupportedEventFeatures)
				require.NoError(t, feddb.RequireRelayCheckpointFeatures(feddb.WithRelayPeerEventFeatures(t.Context(), feddb.SupportedEventFeatures), snapshot))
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
	body, err := feddb.EncodeRelaySourceEvent(event)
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
