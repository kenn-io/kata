package commands

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCronReapSingleRunPreviewApplyAndErrors(t *testing.T) {
	const id = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	var writes atomic.Int64
	var status atomic.Int64
	status.Store(200)
	var stale, missing, lastForce atomic.Bool
	var runStatus, version, reapResponseUID atomic.Value
	runStatus.Store("running")
	version.Store("0.108.0")
	reapResponseUID.Store(id)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/projects":
			_, _ = io.WriteString(w, `{"projects":[{"id":7,"name":"spoke-project"}]}`)
		case r.URL.Path == "/api/v1/projects/7":
			_, _ = io.WriteString(w, `{"project":{"id":7,"name":"spoke-project"}}`)
		case r.URL.Path == "/api/v1/health":
			_, _ = io.WriteString(w, `{"api_schema_version":"`+version.Load().(string)+`"}`)
		case r.Method == http.MethodGet:
			value := `false`
			if stale.Load() {
				value = `true`
			}
			record := `{"run":{"uid":"` + id + `","revision":4,"status":"` + runStatus.Load().(string) + `","created_at":"2026-11-01T00:00:00Z","updated_at":"2026-11-01T00:00:00Z"`
			if !missing.Load() && runStatus.Load().(string) == "running" {
				record += `,"staleness":{"stale":` + value + `,"stale_at":"2026-11-02T00:00:00Z","basis":"default"}`
			}
			_, _ = io.WriteString(w, record+`}}`)
		case r.Method == http.MethodPost:
			writes.Add(1)
			if !strings.HasSuffix(r.URL.Path, "/"+id+"/reap") {
				t.Errorf("unexpected reap path %q", r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			var body struct {
				ExpectedRevision int64 `json:"expected_revision"`
				Force            bool  `json:"force"`
			}
			if err := json.UnmarshalRead(r.Body, &body); err != nil {
				t.Errorf("decode reap body: %v", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if body.ExpectedRevision != 4 {
				t.Errorf("expected_revision = %d, want 4", body.ExpectedRevision)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			lastForce.Store(body.Force)
			if status.Load() != 200 {
				w.WriteHeader(int(status.Load()))
				_, _ = io.WriteString(w, `{"error":{"code":"cron_run_not_stale","message":"run is not stale"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"run":{"uid":"`+reapResponseUID.Load().(string)+`","status":"unknown","revision":5},"events":[]}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(s.Close)
	out, _, err := executeCronCLI(t, s.URL, nil, "run", "reap", id)
	require.NoError(t, err)
	require.Contains(t, out, `"dry_run":true`)
	require.Zero(t, writes.Load())
	require.Contains(t, out, `"action":"not_stale"`)
	stale.Store(true)
	out, _, err = executeCronCLI(t, s.URL, nil, "run", "reap", id)
	require.NoError(t, err)
	require.Contains(t, out, `"action":"would_reap"`)
	require.Zero(t, writes.Load())
	stale.Store(false)
	runStatus.Store("succeeded")
	out, _, err = executeCronCLI(t, s.URL, nil, "run", "reap", id)
	require.NoError(t, err)
	require.Contains(t, out, `"action":"not_running"`)
	require.Zero(t, writes.Load())
	runStatus.Store("running")
	out, _, err = executeCronCLI(t, s.URL, nil, "run", "reap", id, "--force")
	require.NoError(t, err)
	require.Contains(t, out, `"action":"would_reap"`)
	require.Zero(t, writes.Load())
	missing.Store(true)
	out, _, err = executeCronCLI(t, s.URL, nil, "run", "reap", id, "--force")
	require.NoError(t, err)
	require.Contains(t, out, `"action":"unevaluated"`)
	require.Zero(t, writes.Load())
	version.Store("0.107.0")
	_, _, err = executeCronCLI(t, s.URL, nil, "run", "reap", id, "--apply")
	require.ErrorContains(t, err, "0.108.0")
	require.Zero(t, writes.Load())
	version.Store("0.108.0")
	_, _, err = executeCronCLI(t, s.URL, nil, "run", "reap", id, "--apply")
	require.NoError(t, err)
	require.Equal(t, int64(1), writes.Load())
	require.False(t, lastForce.Load())
	_, _, err = executeCronCLI(t, s.URL, nil, "run", "reap", id, "--apply", "--force")
	require.NoError(t, err)
	require.Equal(t, int64(2), writes.Load())
	require.True(t, lastForce.Load())
	reapResponseUID.Store("01ARZ3NDEKTSV4RRFFQ69G5FAW")
	_, _, err = executeCronCLI(t, s.URL, nil, "run", "reap", id, "--apply")
	require.ErrorContains(t, err, "malformed cron reap response")
	reapResponseUID.Store(id)
	status.Store(409)
	_, _, err = executeCronCLI(t, s.URL, nil, "run", "reap", id, "--apply")
	require.ErrorContains(t, err, "run is not stale")
}
