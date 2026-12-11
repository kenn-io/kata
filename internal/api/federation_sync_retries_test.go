package api_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
)

func TestSyncRetriesCodec(t *testing.T) {
	want := map[int64]api.SavedSyncRetry{
		7: {
			FederationSyncRetry: api.FederationSyncRetry{Reason: "refused", HTTPStatus: 403, Failures: 2, NextAttemptAt: time.Date(2026, 1, 1, 0, 15, 0, 0, time.UTC)},
			RecordedAt:          time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		},
	}
	data, err := api.EncodeSyncRetries(want)
	require.NoError(t, err)
	got, err := api.DecodeSyncRetries(data)
	require.NoError(t, err)
	require.Equal(t, want, got)

	for name, value := range map[string]string{
		"newer version": `{"version":2,"retries":{}}`,
		"no version":    `{"retries":{}}`,
		"wrong shape":   `{"version":1,"retries":[1]}`,
		"garbage":       `not json`,
	} {
		got, err := api.DecodeSyncRetries([]byte(value))
		require.Error(t, err, name)
		require.Nil(t, got, name)
	}
}
