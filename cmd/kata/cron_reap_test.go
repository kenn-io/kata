package main

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCronReapSingleRunPreviewApplyAndErrors(t *testing.T) {
	const id = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	var writes int
	status := 200
	stale := false
	missing := false
	version := "0.77.0"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/projects":
			_, _ = io.WriteString(w, `{"projects":[{"id":7,"name":"spoke-project"}]}`)
		case r.URL.Path == "/api/v1/projects/7":
			_, _ = io.WriteString(w, `{"project":{"id":7,"name":"spoke-project"}}`)
		case r.URL.Path == "/api/v1/health":
			_, _ = io.WriteString(w, `{"api_schema_version":"`+version+`"}`)
		case r.Method == http.MethodGet:
			value := `false`
			if stale {
				value = `true`
			}
			record := `{"run":{"uid":"` + id + `","revision":4,"status":"running","created_at":"2026-11-01T00:00:00Z","updated_at":"2026-11-01T00:00:00Z"`
			if !missing {
				record += `,"staleness":{"stale":` + value + `,"stale_at":"2026-11-02T00:00:00Z","basis":"default"}`
			}
			_, _ = io.WriteString(w, record+`}}`)
		case r.Method == http.MethodPost:
			writes++
			require.True(t, strings.HasSuffix(r.URL.Path, "/"+id+"/reap"))
			var body struct {
				ExpectedRevision int64 `json:"expected_revision"`
			}
			require.NoError(t, json.UnmarshalRead(r.Body, &body))
			require.Equal(t, int64(4), body.ExpectedRevision)
			if status != 200 {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":{"code":"project_not_found","message":"project not found"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"run":{"uid":"`+id+`","status":"unknown","revision":5},"events":[]}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(s.Close)
	out, _, err := executeCronCLI(t, s.URL, nil, "run", "reap", id)
	require.NoError(t, err)
	require.Contains(t, out, `"dry_run":true`)
	require.Zero(t, writes)
	require.Contains(t, out, `"action":"not_stale"`)
	out, _, err = executeCronCLI(t, s.URL, nil, "run", "reap", id, "--force")
	require.NoError(t, err)
	require.Contains(t, out, `"action":"would_reap"`)
	require.Zero(t, writes)
	missing = true
	out, _, err = executeCronCLI(t, s.URL, nil, "run", "reap", id, "--force")
	require.NoError(t, err)
	require.Contains(t, out, `"action":"unevaluated"`)
	require.Zero(t, writes)
	version = "0.76.0"
	_, _, err = executeCronCLI(t, s.URL, nil, "run", "reap", id, "--apply")
	require.ErrorContains(t, err, "0.77.0")
	require.Zero(t, writes)
	version = "0.77.0"
	_, _, err = executeCronCLI(t, s.URL, nil, "run", "reap", id, "--apply")
	require.NoError(t, err)
	require.Equal(t, 1, writes)
	status = 404
	_, _, err = executeCronCLI(t, s.URL, nil, "run", "reap", id, "--apply")
	require.ErrorContains(t, err, "project not found")
}
