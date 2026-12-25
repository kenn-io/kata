package feddb

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestCronRunSkippedPayloadRequiresFeature(t *testing.T) {
	for _, tc := range []struct{ kind, payload, required string }{
		{"cron.run.observed", `{"status":"skipped"}`, "cron_run_skipped_v1,cron_v1"},
		{"cron.run.snapshot", `{"status":"skipped"}`, "cron_run_skipped_v1,cron_v1"},
		{"cron.run.observed", `{"status":"succeeded"}`, "cron_v1"},
		{"cron.run.observed", `{"status":"unknown"}`, "cron_v1"},
		{"cron.run.observed", `{"status":`, "cron_v1"},
		{"cron.run.snapshot", `{"status":7}`, "cron_v1"},
		{"cron.run.observed", `{"\u0073tatus":"skipped"}`, "cron_run_skipped_v1,cron_v1"},
		{"cron.job.created", `{"status":"skipped"}`, "cron_v1"},
		{"issue.created", `{"status":"skipped"}`, ""},
	} {
		got, err := PayloadRequiredFeatures(tc.kind, tc.payload)
		require.NoError(t, err)
		require.Equal(t, tc.required, got, tc.kind+" "+tc.payload)
	}
	require.ErrorIs(t, RequireEventFeatures(db.CronEventFeature, CronRunSkippedEventFeature), db.ErrUnsupportedEventFeatures)
	require.NoError(t, RequireEventFeatures(SupportedEventFeatures, CronRunSkippedEventFeature))
}

func TestRelayPayloadFeaturesIncludeSkippedRun(t *testing.T) {
	got, err := relayPayloadFeatures("cron.run.observed", `{"status":"skipped"}`)
	require.NoError(t, err)
	require.Equal(t, CronRunSkippedEventFeature, got)
	got, err = relayPayloadFeatures("cron.run.observed", `{"status":"skipped","summary":{"sessions_incomplete":true}}`)
	require.NoError(t, err)
	require.Equal(t, CronRunSessionsEventFeature+","+CronRunSkippedEventFeature, got)
	got, err = relayPayloadFeatures("cron.run.observed", `{"status":"failed"}`)
	require.NoError(t, err)
	require.Empty(t, got)
}
