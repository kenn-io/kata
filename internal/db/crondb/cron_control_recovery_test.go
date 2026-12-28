package crondb

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

func controlRecoveryEvent(t *testing.T, key string, from, to jsontext.Value, origin string, clock int64) db.RemoteEvent {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"diff": map[string]db.CronResetChange{key: {From: from, To: to}}})
	require.NoError(t, err)
	return db.RemoteEvent{Type: "project.metadata_updated", OriginInstanceUID: origin, Payload: payload, HLCPhysicalMS: clock}
}

func TestCronResetRequestMutationNotRepairedByDeletion(t *testing.T) {
	at := uid.MustTime(passoverJobUID)
	first := db.CronRequest{UID: passoverJobUID, Kind: "run", JobUID: passoverJobUID, DefinitionEventUID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", RequestedBy: "operator", RequestedAt: at, ExpiresAt: at.Add(time.Minute)}
	before, err := encodeCronRequest(first)
	require.NoError(t, err)
	first.RequestedBy = "another-operator"
	after, err := encodeCronRequest(first)
	require.NoError(t, err)
	key := db.CronRequestMetadataPrefix + passoverJobUID
	for _, value := range []jsontext.Value{after, jsontext.Value(`{"note":"malformed"}`)} {
		history := []db.RemoteEvent{controlRecoveryEvent(t, key, before, value, "root", 1), controlRecoveryEvent(t, key, value, jsontext.Value("null"), "root", 2)}
		require.ErrorIs(t, db.ValidateCronResetHistory(history, nil, "root"), db.ErrFederationIngestValidation)
	}
}
