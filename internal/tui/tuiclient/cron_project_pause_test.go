package tuiclient

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// Project state uses its own optional envelope: old daemons can omit fields
// without hiding cron definitions, and an unavailable read is distinguishable.
func TestCronProjectPauseClient(t *testing.T) {
	for _, tc := range []struct {
		name, raw                   string
		paused, invalid, agentsView bool
		controls                    []string
		status                      int
	}{
		{name: "older", raw: `{"project_uid":"example"}`, status: 200},
		{name: "clear", raw: `{"project_pause":null,"controls":["job_pause","project_pause"]}`, controls: []string{"job_pause", "project_pause"}, status: 200},
		{name: "paused", raw: `{"project_pause":{"paused_by":"operator","paused_at":"2026-01-02T03:04:05Z","reason":"Maintenance"},"controls":["project_pause"]}`, paused: true, controls: []string{"project_pause"}, status: 200},
		{name: "malformed", raw: `{"project_pause":{"invalid":true,"reason":""},"controls":["project_pause"]}`, paused: true, invalid: true, controls: []string{"project_pause"}, status: 200},
		{name: "agentsview usage", raw: `{"usage":{"source":"agentsview"}}`, agentsView: true, status: 200},
		{name: "unavailable", raw: `{"error":{"code":"unavailable","message":"unavailable"}}`, status: 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/api/v1/projects/7/cron/capabilities", r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.raw))
			}))
			t.Cleanup(server.Close)
			c := NewClient(server.URL, server.Client())
			state, err := c.ReadCronProjectState(t.Context(), 7)
			if tc.status != 200 {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.paused, state.Pause != nil)
			require.Equal(t, tc.controls, state.Controls)
			require.Equal(t, tc.agentsView, state.AgentsView)
			if tc.paused {
				require.Equal(t, tc.invalid, state.Pause.Invalid)
			}
		})
	}
}
