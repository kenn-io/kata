package db_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// Progress and occurrence state must fence old peers even outside cron events.
func TestRecurringPayloadFeatures(t *testing.T) {
	for _, tc := range []struct {
		kind, payload string
		required      string
	}{
		{"cron.run.observed", `{"summary":{"version":1,"sessions":[{"agent":"codex","session_id":"00000000-0000-4000-8000-000000000001"}]}}`, "cron_run_sessions_v1,cron_v1"},
		{"cron.run.snapshot", `{"summary":{"version":1,"sessions_incomplete":true}}`, "cron_run_sessions_v1,cron_v1"},
		// Feature fencing runs before full ingress validation, including malformed fields.
		{"cron.run.observed", `{"summary":{"sessions":[]}}`, "cron_run_sessions_v1,cron_v1"},
		{"cron.run.snapshot", `{"summary":{"sessions_incomplete":false}}`, "cron_run_sessions_v1,cron_v1"},
		{"cron.run.observed", `{"summary":{"note":"sessions"}}`, "cron_v1"},
		{"issue.created", `{"summary":{"sessions":[]}}`, ""},
		{"cron.job.created", `{"definition":{"action":{"kind":"notify"},"issue":{"kind":"per-run","parent_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV"}}}`, "cron_v1"},
		{"issue.created", `{"metadata":{"cron.occurrence":{"version":1}}}`, "cron_v1"},
		{"issue.created", `{"metadata":{"cron.occurrence":{"version":1},"deadline_on":"2026-01-15[Europe/Paris]"}}`, "cron_v1,issue_date_zone_v1"},
		{"issue.metadata_updated", `{"diff":{"cron.progress.01ARZ3NDEKTSV4RRFFQ69G5FAV":{"to":null}}}`, "cron_v1"},
		{"cron.job.deleted", `{"definition":{"action":{"kind":"notify"},"issue":{"kind":"per-run"}}}`, "cron_v1"},
		{"cron.job.created", `{"definition":{"action":{"kind":"execute"},"issue":{"kind":"per-run"}}}`, "cron_v1"},
		{"issue.created", `{"metadata":{"description":"cron.occurrence"}}`, ""},
		{"issue.created", `{"metadata":{"scheduled_on":"2026-01-15]"}}`, ""},
		{"project.metadata_updated", `{"diff":{"cron.progress.custom":{"to":"value"}}}`, ""},
	} {
		features, e := db.PayloadRequiredFeatures(tc.kind, tc.payload)
		require.NoError(t, e)
		require.Equal(t, tc.required, features)
		if tc.required != "" {
			require.ErrorIs(t, db.RequireEventFeatures("", features), db.ErrUnsupportedEventFeatures)
		}
	}
}

func TestRecurringFeaturesCachePositiveProject(t *testing.T) {
	state := &featureProbeState{}
	database := sql.OpenDB(featureProbeConnector{state: state})
	database.SetMaxOpenConns(1)
	database.SetMaxIdleConns(1)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	projectUID, err := uid.New()
	require.NoError(t, err)
	for range 2 {
		features, err := db.ProjectRequiredEventFeatures(t.Context(), database, projectUID)
		require.NoError(t, err)
		require.Equal(t, db.CronEventFeature, features)
	}
	require.Equal(t, 1, state.probeQueries, "a retained native projection is scanned once per process")
}

// A project holding a skipped run requires its feature on top of cron.
func TestProjectRequiredFeaturesSkippedRun(t *testing.T) {
	projectUID, err := uid.New()
	require.NoError(t, err)
	for _, skipped := range []bool{false, true} {
		state := &featureProbeState{skippedRun: skipped}
		database := sql.OpenDB(featureProbeConnector{state: state})
		t.Cleanup(func() { require.NoError(t, database.Close()) })
		features, err := db.ProjectRequiredEventFeatures(t.Context(), database, projectUID)
		require.NoError(t, err)
		if skipped {
			require.Equal(t, "cron_run_skipped_v1,cron_v1", features)
		} else {
			require.Equal(t, db.CronEventFeature, features)
		}
	}
}

type featureProbeState struct {
	probeQueries int
	skippedRun   bool
}

type featureProbeConnector struct{ state *featureProbeState }

func (c featureProbeConnector) Connect(context.Context) (driver.Conn, error) {
	return &featureProbeConn{state: c.state}, nil
}
func (c featureProbeConnector) Driver() driver.Driver { return featureProbeDriver(c) }

type featureProbeDriver struct{ state *featureProbeState }

func (d featureProbeDriver) Open(string) (driver.Conn, error) {
	return &featureProbeConn{state: d.state}, nil
}

type featureProbeConn struct{ state *featureProbeState }

func (*featureProbeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unused prepare")
}
func (*featureProbeConn) Close() error              { return nil }
func (*featureProbeConn) Begin() (driver.Tx, error) { return nil, errors.New("unused begin") }
func (c *featureProbeConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "SELECT EXISTS") {
		return &featureProbeRows{presence: true, state: c.state}, nil
	}
	if strings.Contains(query, "SELECT 'projection',w.definition_json") {
		return &emptyFeatureProbeRows{}, nil
	}
	if strings.Contains(query, "'projection.job'") {
		c.state.probeQueries++
		return &featureProbeRows{}, nil
	}
	return nil, errors.New("unexpected feature probe query")
}

type emptyFeatureProbeRows struct{}

func (*emptyFeatureProbeRows) Columns() []string         { return []string{"kind", "payload"} }
func (*emptyFeatureProbeRows) Close() error              { return nil }
func (*emptyFeatureProbeRows) Next([]driver.Value) error { return io.EOF }

type featureProbeRows struct {
	presence, seen bool
	state          *featureProbeState
}

func (r *featureProbeRows) Columns() []string {
	if r.presence {
		return []string{"cron_present", "issue_moved", "skipped_run"}
	}
	return []string{"kind", "payload"}
}
func (*featureProbeRows) Close() error { return nil }
func (r *featureProbeRows) Next(values []driver.Value) error {
	if r.seen {
		if r.presence {
			return io.EOF
		}
		return errors.New("unnecessary rows read after native requirement established")
	}
	r.seen = true
	if r.presence {
		values[0] = true
		values[1] = false
		values[2] = r.state.skippedRun
		return nil
	}
	values[0] = "projection.job"
	values[1] = `{"action":{"kind":"notify"},"issue":{"kind":"per-run"}}`
	return nil
}

// Escaping a native metadata key must not change the peer capability fence.
func FuzzRecurringMetadataFeatures(f *testing.F) {
	f.Add(uint64(0), false)
	f.Add(^uint64(0), true)
	f.Fuzz(func(t *testing.T, escapes uint64, progress bool) {
		key := "cron.occurrence"
		if progress {
			key = "cron.progress.01ARZ3NDEKTSV4RRFFQ69G5FAV"
		}
		var encoded strings.Builder
		for i, c := range key {
			if escapes&(1<<i) != 0 {
				fmt.Fprintf(&encoded, `\u%04x`, c)
			} else {
				encoded.WriteRune(c)
			}
		}
		for _, field := range []string{"metadata", "diff"} {
			payload := `{"` + field + `":{"` + encoded.String() + `":null}}`
			features, err := db.PayloadRequiredFeatures("issue.metadata_updated", payload)
			require.NoError(t, err)
			require.Equal(t, "cron_v1", features)
			require.ErrorIs(t, db.RequireEventFeatures("", features), db.ErrUnsupportedEventFeatures)
		}
	})
}
