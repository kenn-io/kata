package daemontest

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/uid"
)

// BeforeCronJobStore runs Before ahead of each PutCronJob, so a test can change
// state between a handler's checks and its write.
type BeforeCronJobStore struct {
	db.Storage
	Before func() error
}

// PutCronJob runs Before, then writes the job unless Before failed.
func (s BeforeCronJobStore) PutCronJob(ctx context.Context, in db.PutCronJob) (db.CronJob, []db.Event, error) {
	if err := s.Before(); err != nil {
		return db.CronJob{}, nil, err
	}
	return s.Storage.PutCronJob(ctx, in)
}

// ForwardingTestConfig makes a server execute replica jobs and forward cron work
// to its hub.
func ForwardingTestConfig(cfg httpd.Config) httpd.Config {
	cfg.CronExecution = config.CronConfig{ReplicaExecute: "all"}
	cfg.FederationPushPending = federation.DirectSpokePushPending(cfg.DB, cfg.Publish().Events)
	cfg.FederationHubClient = federation.CredentialHTTPClient
	return cfg
}

// RecordedWakes records the federation wakes a handler requests. The handler
// runs on a server goroutine, so reads take the same lock.
type RecordedWakes struct {
	mu       sync.Mutex
	projects []int64
	allWakes int
}

// Project records a wake for one project.
func (w *RecordedWakes) Project(projectID int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.projects = append(w.projects, projectID)
}

// All records a wake for every project.
func (w *RecordedWakes) All() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.allWakes++
}

// Snapshot returns the woken projects and the number of wakes for all projects.
func (w *RecordedWakes) Snapshot() ([]int64, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]int64(nil), w.projects...), w.allWakes
}

// CronHTTPUID returns a new UID.
func CronHTTPUID(t *testing.T) string {
	t.Helper()
	value, err := uid.New()
	require.NoError(t, err)
	return value
}

// CronHTTPDefinition returns a valid job definition that runs every minute.
func CronHTTPDefinition(_ *testing.T) cron.JobDefinition {
	return cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 60}, Action: cron.Action{Kind: "execute", Prompt: "Inspect"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Inspection result"}, Overlap: "forbid", Catchup: "all", Options: []byte(`{"model":"example"}`)}
}

// ObserveCronFleetRun records one run through the public write route.
func ObserveCronFleetRun(t *testing.T, env *testenv.Env, projectID int64, job db.CronJob, fields map[string]any) string {
	t.Helper()
	id := CronHTTPUID(t)
	body := map[string]any{"actor": "operator", "job_uid": job.UID, "definition_event_uid": job.DefinitionEventUID, "summary": map[string]any{"version": 1}, "expected_revision": 0}
	maps.Copy(body, fields)
	code, raw := CronHTTP(t, env, http.MethodPut, fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s", projectID, id), body)
	require.Equalf(t, 200, code, "%s", raw)
	return id
}
