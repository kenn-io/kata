package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
)

type snapshotTimingKey struct{}

const snapshotTraceHeader = "X-Kata-Snapshot-Trace"

type snapshotTiming struct {
	phases          map[string]time.Duration
	encode          time.Duration
	encodeMeasured  bool
	transfer        time.Duration
	bytes           int64
	status          int
	hop             string
	traceID         string
	upstreamTraceID string
}

func newSnapshotTraceID() string {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(id[:])
}

func validSnapshotTraceID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func snapshotTimingFrom(ctx context.Context) *snapshotTiming {
	timing, _ := ctx.Value(snapshotTimingKey{}).(*snapshotTiming)
	return timing
}

func (t *snapshotTiming) record(name string, duration time.Duration) {
	// Fixed names only: neither request values nor upstream timing fields belong here.
	switch name {
	case "store", "cursor", "projects", "issues", "links", "detail", "upstream", "body", "rewrite", "target_cursor", "target_store", "target_projects", "target_issues", "target_links", "target_detail":
		t.phases[name] += duration
	}
}

func recordSnapshotPhase(ctx context.Context, name string, started time.Time) {
	if timing := snapshotTimingFrom(ctx); timing != nil {
		timing.record(name, time.Since(started))
	}
}

// recordUpstreamSnapshotTimings accepts only duration-only, fixed-name metrics.
// An upstream header is untrusted: descriptions and arbitrary values are dropped.
func recordUpstreamSnapshotTimings(ctx context.Context, headers []string) {
	timing := snapshotTimingFrom(ctx)
	if timing == nil {
		return
	}
	seen := make(map[string]bool)
	for _, header := range headers {
		for _, field := range strings.Split(header, ",") {
			parts := strings.Split(strings.TrimSpace(field), ";")
			if len(parts) != 2 || !strings.HasPrefix(parts[1], "dur=") {
				continue
			}
			name := parts[0]
			switch name {
			case "cursor", "store", "projects", "issues", "links", "detail":
			default:
				continue
			}
			if seen[name] {
				continue
			}
			seen[name] = true
			ms, err := strconv.ParseFloat(strings.TrimPrefix(parts[1], "dur="), 64)
			if err != nil || math.IsNaN(ms) || math.IsInf(ms, 0) || ms < 0 || ms > 86400000 {
				continue
			}
			timing.record("target_"+name, time.Duration(ms*float64(time.Millisecond)))
		}
	}
}

type snapshotWireWriter struct {
	http.ResponseWriter
	timing *snapshotTiming
}

func (w *snapshotWireWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *snapshotWireWriter) WriteHeader(status int) {
	if w.timing.status != 0 {
		return
	}
	w.timing.status = status
	var fields []string
	for _, name := range []string{"cursor", "store", "projects", "issues", "links", "detail", "upstream", "body", "rewrite", "target_cursor", "target_store", "target_projects", "target_issues", "target_links", "target_detail"} {
		if duration, ok := w.timing.phases[name]; ok {
			fields = append(fields, fmt.Sprintf("%s;dur=%d", name, duration.Round(time.Millisecond).Milliseconds()))
		}
	}
	w.Header().Del("Server-Timing")
	w.Header().Del(snapshotTraceHeader)
	if w.timing.traceID != "" {
		w.Header().Set(snapshotTraceHeader, w.timing.traceID)
	}
	if len(fields) != 0 {
		w.Header().Set("Server-Timing", strings.Join(fields, ", "))
	}
	w.ResponseWriter.WriteHeader(status)
}
func (w *snapshotWireWriter) Write(body []byte) (int, error) {
	if w.timing.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	started := time.Now()
	n, err := w.ResponseWriter.Write(body)
	w.timing.transfer += time.Since(started)
	w.timing.bytes += int64(n)
	return n, err
}

// snapshotEncodingWriter measures time spent writing within JSON serialization,
// allowing the serializer's CPU time to be separated from downstream writes.
type snapshotEncodingWriter struct {
	http.ResponseWriter
	writeTime time.Duration
	timing    *snapshotTiming
}

func (w *snapshotEncodingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *snapshotEncodingWriter) Write(body []byte) (int, error) {
	started := time.Now()
	n, err := w.ResponseWriter.Write(body)
	w.writeTime += time.Since(started)
	return n, err
}

func withSnapshotEncoding(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if timing := snapshotTimingFrom(r.Context()); timing != nil && r.URL.Path == "/api/v1/ui/snapshot" {
			next.ServeHTTP(&snapshotEncodingWriter{ResponseWriter: w, timing: timing}, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func withSnapshotTiming(cfg ServerConfig, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || (r.URL.Path != "/api/v1/ui/snapshot" && r.URL.Path != webDaemonProxyPrefix+"/api/v1/ui/snapshot") {
			next.ServeHTTP(w, r)
			return
		}
		timing := &snapshotTiming{phases: make(map[string]time.Duration), hop: "direct", traceID: newSnapshotTraceID()}
		ctx := context.WithValue(r.Context(), snapshotTimingKey{}, timing)
		ctx = db.WithUISnapshotTiming(ctx, timing.record)
		wire := &snapshotWireWriter{ResponseWriter: w, timing: timing}
		next.ServeHTTP(wire, r.WithContext(ctx))
		cfg.logger().InfoContext(ctx, "ui snapshot completed", "hop", timing.hop, "status", timing.status,
			"trace_id", timing.traceID, "upstream_trace_id", timing.upstreamTraceID,
			"bytes", timing.bytes, "encode_measured", timing.encodeMeasured,
			"encode_ms", timing.encode.Milliseconds(), "transfer_ms", timing.transfer.Milliseconds())
	})
}

// snapshotMarshalJSON is shared by Huma's JSON formats.
func snapshotMarshalJSON(w io.Writer, value any, marshal func(io.Writer, any) error) error {
	if writer, ok := w.(*snapshotEncodingWriter); ok {
		writer.timing.encodeMeasured = true
		started := time.Now()
		before := writer.writeTime
		err := marshal(w, value)
		writer.timing.encode += time.Since(started) - (writer.writeTime - before)
		return err
	}
	return marshal(w, value)
}
