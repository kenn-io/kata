package daemon

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestEventDisplayContribution(t *testing.T) {
	event := db.Event{Type: "issue.updated", Payload: `{"attributed_teammate":"writer"}`, Actor: "actor", ContentHash: "unchanged"}
	envelope := eventToEnvelope(event)
	data, err := json.Marshal(envelope)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(data, &fields))
	require.Equal(t, "writer", fields["attributed_teammate"])
	require.Equal(t, event.Payload, string(envelope.Payload))
	require.Equal(t, event.ContentHash, envelope.ContentHash)
}
