package db

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
)

func controlRecoveryEvent(t *testing.T, key string, from, to jsontext.Value, origin string, clock int64) RemoteEvent {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"diff": map[string]CronResetChange{key: {From: from, To: to}}})
	require.NoError(t, err)
	return RemoteEvent{Type: "project.metadata_updated", OriginInstanceUID: origin, Payload: payload, HLCPhysicalMS: clock}
}

// An exact later root deletion recovers legacy opaque values without accepting
// unrepaired, forged, regressing or currently malformed signed-reset state.
func TestCronResetDeletedLegacyControls(t *testing.T) {
	for _, key := range []string{"cron.pause", "cron.request." + passoverJobUID, "cron.request.legacy"} {
		for _, mode := range []string{"repaired", "unrepaired", "wrong-origin", "wrong-repair-origin", "mismatched-old", "not-later", "current-malformed"} {
			t.Run(key+"/"+mode, func(t *testing.T) {
				legacy := controlRecoveryEvent(t, key, jsontext.Value("null"), jsontext.Value(`{"note":"legacy"}`), "root", 1)
				repair := controlRecoveryEvent(t, key, jsontext.Value(`{"note":"legacy"}`), jsontext.Value("null"), "root", 2)
				history := []RemoteEvent{legacy, repair}
				current := []RemoteEvent{{Type: "project.metadata_updated", OriginInstanceUID: "root", Payload: jsontext.Value(`{"diff":{}}`)}}
				switch mode {
				case "unrepaired":
					history = history[:1]
				case "wrong-origin":
					history[0].OriginInstanceUID = "spoke"
				case "wrong-repair-origin":
					history[1].OriginInstanceUID = "spoke"
				case "mismatched-old":
					history[1] = controlRecoveryEvent(t, key, jsontext.Value(`{"note":"different"}`), jsontext.Value("null"), "root", 2)
				case "not-later":
					history[1].HLCPhysicalMS = 0
				case "current-malformed":
					current = []RemoteEvent{legacy}
				}
				err := ValidateCronResetHistory(history, current, "root")
				if mode == "repaired" {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, ErrFederationIngestValidation)
				}
			})
		}
	}
}

// All controls in one event remain independently validated, including when a
// repaired historical cutoff shares a diff with malformed non-passover state.
func TestCronControlMixedHistory(t *testing.T) {
	good := jsontext.Value(`{"version":1,"through":"2026-01-02T03:04:05Z","by":"operator"}`)
	for _, key := range []string{"cron.pause", "cron.request." + passoverJobUID} {
		changes := map[string]CronResetChange{
			"cron.passover":                  {From: jsontext.Value("null"), To: jsontext.Value("false")},
			"cron.pause":                     {From: jsontext.Value("null"), To: jsontext.Value(`{"paused_by":"operator","paused_at":"2026-01-02T03:04:05Z","reason":"maintenance"}`)},
			"cron.request." + passoverJobUID: {From: jsontext.Value("null"), To: jsontext.Value("null")},
		}
		changes[key] = CronResetChange{From: jsontext.Value("null"), To: jsontext.Value("false")}
		payload, err := json.Marshal(map[string]any{"diff": changes})
		require.NoError(t, err)
		history := []RemoteEvent{{Type: "project.metadata_updated", OriginInstanceUID: "root", Payload: payload, HLCPhysicalMS: 1}}
		repairPayload, err := json.Marshal(map[string]any{"diff": map[string]CronResetChange{"cron.passover": {From: jsontext.Value("false"), To: good}}})
		require.NoError(t, err)
		repair := RemoteEvent{Type: "project.metadata_updated", OriginInstanceUID: "root", Payload: repairPayload, HLCPhysicalMS: 2}
		require.ErrorIs(t, ValidateCronResetHistory(append(history, repair), []RemoteEvent{repair}, "root"), ErrFederationIngestValidation, key)
	}
}
