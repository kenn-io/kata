package daemon

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSnapshotTimingCompletionLogContainsOnlyMeasurements(t *testing.T) {
	var logs bytes.Buffer
	cfg := ServerConfig{Logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	handler := withSnapshotTiming(cfg, withSnapshotEncoding(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		timing := snapshotTimingFrom(r.Context())
		timing.record("store", 2*time.Millisecond)
		timing.record("private-sentinel", time.Second)
		w.Header().Set("Server-Timing", `private-sentinel;desc="private"`)
		w.WriteHeader(http.StatusOK)
		err := snapshotMarshalJSON(w, nil, func(w io.Writer, _ any) error {
			_, err := io.WriteString(w, `{"fixture":true}`)
			return err
		})
		require.NoError(t, err)
	})))
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/ui/snapshot?text=private-sentinel", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, "store;dur=2", response.Header().Get("Server-Timing"))
	require.Contains(t, logs.String(), `"status":200`)
	require.Contains(t, logs.String(), `"bytes":16`)
	require.Contains(t, logs.String(), `"encode_ms":`)
	require.Contains(t, logs.String(), `"transfer_ms":`)
	require.False(t, strings.Contains(logs.String(), "private-sentinel"))
}

func TestUpstreamSnapshotTimingRejectsUntrustedMetrics(t *testing.T) {
	timing := &snapshotTiming{phases: make(map[string]time.Duration)}
	ctx := context.WithValue(t.Context(), snapshotTimingKey{}, timing)
	recordUpstreamSnapshotTimings(ctx, []string{
		`store;dur=12, issues;dur=NaN, private;dur=2, links;dur=2;desc="private", detail;dur=999999999`,
	})
	require.Equal(t, map[string]time.Duration{"target_store": 12 * time.Millisecond}, timing.phases)
}

func TestSnapshotTimingIgnoresCallerTraceIdentifier(t *testing.T) {
	var logs bytes.Buffer
	cfg := ServerConfig{Logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	handler := withSnapshotTiming(cfg, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	}))
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/ui/snapshot", nil)
	request.Header.Set("X-Kata-Snapshot-Trace", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	id := response.Header().Get("X-Kata-Snapshot-Trace")
	require.Regexp(t, `^[0-9a-f]{32}$`, id)
	require.NotEqual(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", id)
	require.Contains(t, logs.String(), id)
	require.NotContains(t, logs.String(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
}
