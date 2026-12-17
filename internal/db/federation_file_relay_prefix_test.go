package db_test

import (
	"context"
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

type relayPrefixBackend struct{}

func (relayPrefixBackend) AuthorizeRelayReleasePrefix(ctx context.Context, projectUID string, events []db.RemoteEvent) (int, error) {
	return db.AuthorizeRelayReleasePrefix(ctx, nil, nil, projectUID, events)
}

func TestRelayRemoteFileEvidencePrefix(t *testing.T) {
	events := []db.RemoteEvent{
		{Type: "issue.created", Payload: jsontext.Value(`{}`)},
		{Type: "issue.closed", Payload: jsontext.Value(`{"evidence":[{"type":"file","file":{"resolver_id":"v1:abc"}}]}`)},
	}
	var envelopes []db.RelayEnvelope
	for _, event := range events {
		var err error
		event.ContentHash, err = db.RemoteEventContentHash(event)
		require.NoError(t, err)
		body, err := db.EncodeRelaySourceEvent(event)
		require.NoError(t, err)
		envelopes = append(envelopes, db.RelayEnvelope{Stream: db.RelayStreamEvent, Body: body})
	}
	oldFeatures := db.MergeEventFeatures(db.CronRunSessionsEventFeature, db.CronRunSummaryV2Feature, db.CronWorkflowArgvEventFeature)
	old := db.WithRelayPeerEventFeatures(t.Context(), oldFeatures)
	prefix, err := db.RelayEventFeaturePrefix(old, relayPrefixBackend{}, "", envelopes)
	require.NoError(t, err)
	require.Len(t, prefix, 1)
	require.Equal(t, "issue.created", prefix[0].Type)
	_, err = db.RelayEventFeaturePrefix(old, relayPrefixBackend{}, "", envelopes[1:])
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	prefix, err = db.RelayEventFeaturePrefix(db.WithRelayPeerEventFeatures(t.Context(), db.SupportedEventFeatures), relayPrefixBackend{}, "", envelopes)
	require.NoError(t, err)
	require.Len(t, prefix, 2)
}
