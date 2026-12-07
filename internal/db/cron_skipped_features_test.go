package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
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
	require.ErrorIs(t, RequireEventFeatures(CronEventFeature, CronRunSkippedEventFeature), ErrUnsupportedEventFeatures)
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

func TestValidateCronRunSkippedShape(t *testing.T) {
	job, definition, issue := newUID(t), newUID(t), newUID(t)
	started := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	ended := started.Add(time.Second)
	valid := func() CronRun {
		return CronRun{UID: newUID(t), ProjectID: 1, JobUID: &job, DefinitionEventUID: &definition, Actor: "worker", Status: "skipped", Summary: cron.Summary{Version: 1}, EndedAt: &ended}
	}
	require.NoError(t, validateCronRun(valid()))
	for name, mutate := range map[string]func(*CronRun){
		"issue uid":     func(r *CronRun) { r.IssueUID = &issue },
		"started at":    func(r *CronRun) { r.StartedAt = &started },
		"no ended at":   func(r *CronRun) { r.EndedAt = nil },
		"unknown state": func(r *CronRun) { r.Status = "skippedd" },
	} {
		run := valid()
		mutate(&run)
		require.ErrorIs(t, validateCronRun(run), cron.ErrInvalid, name)
	}
	other := valid()
	other.Status, other.EndedAt, other.StartedAt, other.IssueUID = "succeeded", nil, &started, &issue
	require.NoError(t, validateCronRun(other), "the skipped shape applies only to skipped runs")
}

func TestCronRunStatusFinal(t *testing.T) {
	for _, tc := range []struct {
		from, to string
		final    bool
	}{
		{"skipped", "skipped", false},
		{"running", "skipped", true},
		{"skipped", "succeeded", true},
		{"running", "succeeded", false},
	} {
		require.Equal(t, tc.final, cronRunStatusFinal(tc.from, tc.to), tc.from+" to "+tc.to)
	}
	value := CronRun{Status: "skipped"}
	_, err := continueCronRun(&value, CronRun{Status: "running", Revision: 1}, ObserveCronRun{ExpectedRevision: 1}, "", "")
	require.ErrorIs(t, err, ErrCronConflict)
}
