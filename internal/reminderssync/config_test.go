package reminderssync

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func testConfig() Config {
	return Config{ListID: "list-1", StatusSync: "two-way", TitlePrefix: new(true)}
}

func TestConfigRoundTripKeepsPublicSettings(t *testing.T) {
	c := testConfig()
	c.Since = "2026-12-19"
	raw, err := EncodeConfig(c)
	require.NoError(t, err)
	got, err := DecodeConfig(raw)
	require.NoError(t, err)
	require.Equal(t, "list-1", got.ListID)
	require.Equal(t, "two-way", got.StatusSync)
	require.Equal(t, "2026-12-19T00:00:00Z", got.Since)
	require.True(t, got.UseTitlePrefix())
}

func TestConfigRejectsPrivateAndUnsafeValues(t *testing.T) {
	for _, id := range []string{"", " list", "list\n1", string([]byte{0xff})} {
		require.Error(t, ValidateID(id))
	}
	raw, err := EncodeConfig(Config{ListID: "list-1"})
	require.NoError(t, err)
	_, err = DecodeConfig(jsontext.Value(string(raw)[:len(raw)-1] + `,"token":"secret"}`))
	require.Error(t, err)
	_, err = ParseSince("2026-12-19T00:00:00.123Z")
	require.Error(t, err)
}

func TestCheckpointIsPrivateAndBounded(t *testing.T) {
	raw, err := EncodeConfig(Config{ListID: "list-1"})
	require.NoError(t, err)
	at := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	with, err := WithCheckpoint(raw, Checkpoint{Versions: map[string]ReminderVersion{
		"reminder/1": {Hash: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", FirstSeen: at, Version: at},
	}})
	require.NoError(t, err)
	decoded, err := DecodeCheckpoint(with)
	require.NoError(t, err)
	require.Contains(t, decoded.Versions, "reminder/1")
	public, err := DecodeConfig(with)
	require.NoError(t, err)
	require.Equal(t, "list-1", public.ListID)
}
