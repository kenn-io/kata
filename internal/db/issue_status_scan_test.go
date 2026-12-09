package db_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"hegel.dev/go/hegel"
)

func TestIssueSyncBindingTimestampAlwaysAdvances(t *testing.T) {
	previous := time.Date(2026, 9, 29, 12, 0, 0, 123000000, time.UTC)
	for _, now := range []time.Time{previous.Add(-time.Hour), previous, previous.Add(time.Nanosecond)} {
		require.Equal(t, previous.Add(time.Millisecond), db.NextIssueSyncBindingUpdatedAt(previous, now))
	}
	require.Equal(t, previous.Add(time.Second), db.NextIssueSyncBindingUpdatedAt(previous, previous.Add(time.Second)))
}

func TestIssueStatusScanRejectsInvalidProgressAndConfigInjection(t *testing.T) {
	for _, config := range []string{`null`, `[]`, `{"_status_sync":null}`, `{"_status_sync":{"pending":{"after":2,"through":1}}}`, `{"_status_sync":{"sweep":{"after":-1}}}`, `{"_status_sync":{"locator_page":-1}}`, `{"_status_sync":{"unexpected":true}}`} {
		_, err := db.DecodeIssueStatusScan(jsontext.Value(config))
		require.Error(t, err)
	}
	previous := jsontext.Value(`{"status_sync":"two-way","_status_sync":{"pending":{"after":1,"through":5},"sweep":{"after":3,"through":6}}}`)
	next := jsontext.Value(`{"status_sync":"one-way","_status_sync":{"pending":{"after":99,"through":99}}}`)
	merged, err := db.PreserveIssueStatusScanConfig(previous, next)
	require.NoError(t, err)
	state, err := db.DecodeIssueStatusScan(merged)
	require.NoError(t, err)
	require.Equal(t, int64(1), state.Pending.After)
	require.Equal(t, int64(3), state.Sweep.After)
	mode, err := db.IssueStatusMode(merged)
	require.NoError(t, err)
	require.Equal(t, "one-way", mode)
	public, err := db.PublicIssueSyncConfig(merged)
	require.NoError(t, err)
	require.JSONEq(t, `{"status_sync":"one-way"}`, string(public))
}

func TestIssueSyncConfigRestorePreservesOnlyPublicationBaselinesProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		count := hegel.Draw(ht, hegel.Integers(1, 8))
		baselines := make(map[string]db.IssuePublicationContentBaseline, count)
		for i := range count {
			hash := fmt.Sprintf("%064x", hegel.Draw(ht, hegel.Integers(0, 1<<20)))
			at := time.Unix(int64(hegel.Draw(ht, hegel.Integers(1, 2_000_000_000))), 0).UTC()
			baselines[fmt.Sprintf("task:%d", i)] = db.IssuePublicationContentBaseline{Hash: hash, At: at}
		}
		baselineJSON, err := json.Marshal(baselines, json.Deterministic(true))
		require.NoError(ht, err)
		config := jsontext.Value(`{"project_id":"project-1","status_sync":"one-way","_status_sync":{"pending":{"after":0,"through":0},"sweep":{"after":0,"through":0}},"_provider_checkpoint":{"versions":{"task:stale":{"hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","first_seen":"2026-09-29T00:00:00Z","version":"2026-09-29T00:00:00Z"}},"missing_after":"task:stale","publication_content_baselines":` + string(baselineJSON) + `}}`)

		restored, err := db.IssueSyncConfigForRestore(config)
		require.NoError(ht, err)
		var got struct {
			StatusScan         map[string]jsontext.Value `json:"_status_sync"`
			ProviderCheckpoint struct {
				Versions                    map[string]jsontext.Value                     `json:"versions"`
				MissingAfter                string                                        `json:"missing_after"`
				PublicationContentBaselines map[string]db.IssuePublicationContentBaseline `json:"publication_content_baselines"`
			} `json:"_provider_checkpoint"`
		}
		require.NoError(ht, json.Unmarshal(restored, &got))
		require.Nil(ht, got.StatusScan)
		require.Nil(ht, got.ProviderCheckpoint.Versions)
		require.Empty(ht, got.ProviderCheckpoint.MissingAfter)
		require.Equal(ht, baselines, got.ProviderCheckpoint.PublicationContentBaselines)
	}, hegel.WithTestCases(32))
}

func TestIssueSyncConfigComparisonIgnoresPrivateProgress(t *testing.T) {
	left := jsontext.Value(`{"status_sync":"two-way","title_prefix":true}`)
	right := jsontext.Value(`{"title_prefix":true,"_status_sync":{"pending":{"after":1,"through":2},"sweep":{"after":0,"through":2}},"status_sync":"two-way"}`)
	match, err := db.IssueSyncConfigMatches(left, right)
	require.NoError(t, err)
	require.True(t, match)
	match, err = db.IssueSyncConfigMatches(left, jsontext.Value(`{"status_sync":"one-way","title_prefix":true}`))
	require.NoError(t, err)
	require.False(t, match)
}

func TestTwentyStatusConfigSeparatesClassificationFromWriteTarget(t *testing.T) {
	left := jsontext.Value(`{"status_sync":"two-way","closed_status":"DONE","open_status":"TODO","open_statuses":["TODO","IN_PROGRESS"]}`)
	for _, tc := range []struct {
		name, config string
		match        bool
	}{
		{"write-target", `{"status_sync":"two-way","closed_status":"DONE","open_status":"IN_PROGRESS","open_statuses":["TODO","IN_PROGRESS"]}`, true},
		{"mode", `{"status_sync":"one-way","closed_status":"DONE","open_status":"TODO","open_statuses":["TODO","IN_PROGRESS"]}`, true},
		{"closed-classification", `{"status_sync":"two-way","closed_status":"COMPLETE","open_status":"TODO","open_statuses":["TODO","IN_PROGRESS"]}`, false},
		{"open-classification", `{"status_sync":"two-way","closed_status":"DONE","open_status":"TODO","open_statuses":["TODO"]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			match, err := db.IssueSyncContentConfigMatches(left, jsontext.Value(tc.config))
			require.NoError(t, err)
			require.Equal(t, tc.match, match)
		})
	}
}

func TestPublicationBaselineRejectsUnknownMembers(t *testing.T) {
	config := jsontext.Value(`{"_provider_checkpoint":{"publication_content_baselines":{"task:old":{"hash":"abc","at":"2026-01-01T00:00:00Z","future":true}}}}`)
	_, err := db.WithIssueSyncPublicationContentBaseline(config, "task:new", db.IssuePublicationContentBaseline{Hash: "def", At: time.Now()})
	require.ErrorIs(t, err, db.ErrImportValidation)
}
