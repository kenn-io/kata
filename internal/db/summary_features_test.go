package db_test

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"hegel.dev/go/hegel"
)

func TestSummaryPayloadFeatures(t *testing.T) {
	for _, kind := range []string{"cron.run.observed", "cron.run.snapshot"} {
		for _, field := range []string{`"trigger":"catchup"`, `"reason":"failed"`, `"usage":{"model":"m"}`, `"steps":[]`, `"log_ref":"urn:example:run"`} {
			payload := `{"summary":{"version":1,` + field + `}}`
			features, err := feddb.PayloadRequiredFeatures(kind, payload)
			require.NoError(t, err)
			require.Equal(t, "cron_run_summary_v2,cron_v1", features)
			_, wireFeatures, err := feddb.FederationEventPayloadWireVersion(kind, jsontext.Value(payload))
			require.NoError(t, err)
			require.Equal(t, features, wireFeatures)
		}
		features, err := feddb.PayloadRequiredFeatures(kind, `{"summary":{"version":1,"message":"reason: failed"}}`)
		require.NoError(t, err)
		require.Equal(t, "cron_v1", features)
	}
	features, err := feddb.PayloadRequiredFeatures("issue.created", `{"summary":{"version":1,"reason":"failed"}}`)
	require.NoError(t, err)
	require.Empty(t, features)
}

func TestSummaryPayloadFeaturesAcceptEscapedV1Message(t *testing.T) {
	message := strings.Repeat(`\u4e2d`, 11000)
	payload := `{"summary":{"version":1,"reason":"failed","message":"` + message + `"}}`
	features, err := feddb.PayloadRequiredFeatures("cron.run.observed", payload)
	require.NoError(t, err)
	require.Equal(t, "cron_run_summary_v2,cron_v1", features)
}

// Transport compatibility follows the retained bytes even when a replacement
// has removed the same v2 evidence from the current project projection.
func TestSummaryRetainedRelayFeatures(t *testing.T) {
	for _, kind := range []string{"cron.run.observed", "cron.run.snapshot"} {
		var err error
		event := db.RemoteEvent{Type: kind, Payload: jsontext.Value(`{"summary":{"version":1,"steps":[]}}`)}
		event.ContentHash, err = db.RemoteEventContentHash(event)
		require.NoError(t, err)
		body, err := feddb.EncodeRelaySourceEvent(event)
		require.NoError(t, err)
		envelope := db.RelayEnvelope{Stream: db.RelayStreamEvent, Body: body}
		required, err := feddb.RelayEnvelopeRequiredFeatures(envelope)
		require.NoError(t, err)
		require.Equal(t, "cron_run_summary_v2,cron_v1", required)
		corrupted := bytes.Replace(body, []byte(kind), []byte("cron.run.modified"), 1)
		_, err = feddb.RelayEnvelopeRequiredFeatures(db.RelayEnvelope{Stream: db.RelayStreamEvent, Body: corrupted})
		require.ErrorIs(t, err, db.ErrFederationIngestValidation)
		require.ErrorIs(t, err, db.ErrRemoteEventHashMismatch)
		records, err := json.Marshal([][]byte{body})
		require.NoError(t, err)
		for _, snapshot := range []db.RootResetSnapshot{{Events: records, Entities: []byte(`[]`)}, {Events: []byte(`[]`), Entities: records}} {
			require.ErrorIs(t, feddb.RequireRelayCheckpointFeatures(feddb.WithRelayPeerEventFeatures(t.Context(), "cron_v1"), snapshot), db.ErrUnsupportedEventFeatures)
			require.NoError(t, feddb.RequireRelayCheckpointFeatures(feddb.WithRelayPeerEventFeatures(t.Context(), feddb.SupportedEventFeatures), snapshot))
			require.NoError(t, feddb.RequireRelayCheckpointFeatures(t.Context(), snapshot))
		}
	}
}

// Batch requirements form a set regardless of ordering, repeated members or
// grouping. Advertisements may contain harmless duplicate/whitespace entries.
func TestSummaryFeatureUnionProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		a := hegel.Draw(ht, hegel.Text())
		b := hegel.Draw(ht, hegel.Text())
		c := hegel.Draw(ht, hegel.Text())
		want := feddb.MergeEventFeatures(a, b, c)
		require.Equal(ht, want, feddb.MergeEventFeatures(c, b, a))
		require.Equal(ht, want, feddb.MergeEventFeatures(feddb.MergeEventFeatures(a, b), c))
		require.Equal(ht, want, feddb.MergeEventFeatures(want, want))
	}, hegel.WithTestCases(2000), hegel.WithDatabase(t.TempDir()))
}
