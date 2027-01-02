package tuiclient

import (
	"encoding/json/v2"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
)

// The daemon's answer must show the definition in the state asked for; a bare
// 2xx from a proxy is not an archive.
func TestCronClientArchiveChecksAnswer(t *testing.T) {
	job, flow := pausedNative(), workflowRecord()
	live, archived := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC), time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		change CronArchiveChange
		body   func() any
		ok     bool
	}{
		{"empty answer", CronArchiveChange{UID: job.UID}, func() any { return map[string]any{} }, false},
		{"job still live", CronArchiveChange{UID: job.UID}, func() any { return map[string]any{"job": api.CronJobFrom(job)} }, false},
		{"job archived", CronArchiveChange{UID: job.UID}, func() any {
			j := job
			j.DeletedAt = &archived
			return map[string]any{"job": api.CronJobFrom(j)}
		}, true},
		{"other job", CronArchiveChange{UID: cronTestIssue}, func() any {
			j := job
			j.DeletedAt = &archived
			return map[string]any{"job": api.CronJobFrom(j)}
		}, false},
		{"job restore still archived", CronArchiveChange{UID: job.UID, Restore: true}, func() any {
			j := job
			j.DeletedAt = &archived
			return map[string]any{"job": api.CronJobFrom(j)}
		}, false},
		{"job restored", CronArchiveChange{UID: job.UID, Restore: true}, func() any { return map[string]any{"job": api.CronJobFrom(job)} }, true},
		{"workflow empty", CronArchiveChange{UID: flow.UID, Workflow: true}, func() any { return map[string]any{} }, false},
		{"workflow still live", CronArchiveChange{UID: flow.UID, Workflow: true}, func() any { return map[string]any{"workflow": api.CronWorkflowFrom(flow)} }, false},
		{"workflow archived", CronArchiveChange{UID: flow.UID, Workflow: true}, func() any {
			f := flow
			f.DeletedAt = &live
			return map[string]any{"workflow": api.CronWorkflowFrom(f)}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) { respondJSON(t, w, tc.body()) })
			tc.change.ExpectedEventUID = "01ARZ3NDEKTSV4RRFFQ69G5FB2"
			err := client.ArchiveCronDefinition(t.Context(), 7, tc.change)
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

// withExtraMember adds a member a newer daemon might send to the answer's
// job or workflow.
func withExtraMember(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	for _, key := range []string{"job", "workflow"} {
		if record, ok := body[key]; ok {
			raw, err := json.Marshal(record)
			require.NoError(t, err)
			var fields map[string]any
			require.NoError(t, json.Unmarshal(raw, &fields))
			fields["next_gen_field"] = map[string]any{"v": 2}
			body[key] = fields
		}
	}
	return body
}

// A daemon that adds members to its answer still committed the change.
func TestCronClientArchiveToleratesNewerAnswer(t *testing.T) {
	archived := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	job, flow := pausedNative(), workflowRecord()
	job.DeletedAt, flow.DeletedAt = &archived, &archived
	for _, tc := range []struct {
		name   string
		change CronArchiveChange
		body   map[string]any
	}{
		{"job", CronArchiveChange{UID: job.UID}, map[string]any{"job": api.CronJobFrom(job)}},
		{"workflow", CronArchiveChange{UID: flow.UID, Workflow: true}, map[string]any{"workflow": api.CronWorkflowFrom(flow)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := withExtraMember(t, tc.body)
			client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) { respondJSON(t, w, body) })
			tc.change.ExpectedEventUID = "01ARZ3NDEKTSV4RRFFQ69G5FB2"
			require.NoError(t, client.ArchiveCronDefinition(t.Context(), 7, tc.change))
		})
	}
}
