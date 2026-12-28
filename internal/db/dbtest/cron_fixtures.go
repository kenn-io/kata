package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// CronAccessRestricted limits who can define and see the project's jobs to teams, and
// returns the new policy.
func CronAccessRestricted(t *testing.T, store db.Storage, project db.Project) db.ProjectCronAccessPolicy {
	t.Helper()
	policy, err := store.CronAccessPolicy(t.Context(), project.UID)
	require.NoError(t, err)
	policy.Define = db.CronGrant{Mode: "teams"}
	policy.Observe = db.CronGrant{Mode: "teams"}
	policy, _, err = store.SetCronAccessPolicy(t.Context(), policy, "owner")
	require.NoError(t, err)
	return policy
}

// SeedPassover replaces the project's stored metadata.
func SeedPassover(t *testing.T, s db.Storage, pid int64, values map[string]jsontext.Value) {
	t.Helper()
	raw, e := json.Marshal(values)
	require.NoError(t, e)
	q := s.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, e = q.ExecContext(t.Context(), `UPDATE projects SET metadata=$1 WHERE id=$2`, string(raw), pid)
	require.NoError(t, e)
}

// RecurringFixture creates a project with one repeating job and returns the job,
// its parent issue and its progress.
func RecurringFixture(t *testing.T, s db.Storage, catchup string, trigger ...cron.Trigger) (db.Project, db.Issue, db.CronJob, cron.RecurringProgress) {
	t.Helper()
	p, e := s.CreateProject(t.Context(), "recurring-project")
	require.NoError(t, e)
	owner := "worker/child"
	parent, _, e := s.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: p.ID, Title: "Ongoing commitment", Author: "operator", Owner: &owner})
	require.NoError(t, e)
	j := cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 7200}, Action: cron.Action{Kind: "notify", Recipient: "current-owner-or-author"}, Issue: &cron.IssuePolicy{Kind: "per-run", ParentUID: parent.UID, Title: "Review service"}, Overlap: "allow", Catchup: catchup}
	if len(trigger) != 0 {
		j.Trigger = trigger[0]
	}
	job, events, e := s.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Periodic review", Actor: "operator", Definition: j})
	require.NoError(t, e)
	require.Len(t, events, 2)
	parent, e = s.IssueByID(t.Context(), parent.ID)
	require.NoError(t, e)
	var values map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(parent.Metadata), &values))
	var progress cron.RecurringProgress
	require.NoError(t, json.Unmarshal(values["cron.progress."+job.UID], &progress))
	require.NoError(t, progress.Validate())
	return p, parent, job, progress
}

// RecurringProbeQuerier is the part of a store's connection that the probe reads.
type RecurringProbeQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// RecurringCountingProbe records how many rows each query returned.
type RecurringCountingProbe struct {
	RecurringProbeQuerier
	Candidates []int
	NativeOnly bool
}

// QueryContext counts the rows of the query, then runs it again for the caller.
func (p *RecurringCountingProbe) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	rows, err := p.RecurringProbeQuerier.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	count := 0
	for rows.Next() {
		count++
	}
	err = rows.Err()
	closeErr := rows.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if !p.NativeOnly || strings.Contains(query, "'projection.job'") {
		p.Candidates = append(p.Candidates, count)
	}
	return p.RecurringProbeQuerier.QueryContext(ctx, query, args...)
}

// MustUID returns a new identifier.
func MustUID(t *testing.T) string {
	t.Helper()
	id, err := uid.New()
	require.NoError(t, err)
	return id
}

// CheckCronDeliveryConsistent commits delivery and a definition change after the parent read.
func CheckCronDeliveryConsistent(t *testing.T, s db.Storage, setStage func(func(context.Context) error)) {
	p, _, j, progress := RecurringFixture(t, s, "all")
	now := progress.Anchor.Add(5 * time.Hour)
	setStage(func(ctx context.Context) error {
		setStage(nil)
		if _, err := s.DispatchRecurringCron(ctx, db.DispatchRecurringCronIn{ProjectID: p.ID, JobUID: j.UID, ExpectedEventUID: j.DefinitionEventUID, Now: now}); err != nil {
			return err
		}
		changed := j.Definition
		changed.Enabled = false
		_, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, UID: j.UID, Name: j.Name, Actor: "operator", Definition: changed, ExpectedEventUID: j.DefinitionEventUID})
		return err
	})
	rows, err := s.RecurringCronDelivery(t.Context(), db.CronDeliveryQuery{ProjectID: p.ID, JobUID: j.UID}, now)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.True(t, rows[0].Job.Definition.Enabled)
	require.Equal(t, progress.Through, *rows[0].Delivery.Through)
	require.Nil(t, rows[0].Delivery.LastChild)
	after := CronDelivery(t, s, p, j, now)
	require.Equal(t, "disabled", after.Reason)
	require.Equal(t, now, *after.Through)
	require.NotNil(t, after.LastChild)
}

// CronDelivery returns how far the job has delivered its runs.
func CronDelivery(t *testing.T, s db.Storage, p db.Project, j db.CronJob, now time.Time) *db.RecurringDelivery {
	t.Helper()
	out, err := s.RecurringCronDelivery(t.Context(), db.CronDeliveryQuery{ProjectID: p.ID, JobUID: j.UID}, now)
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.NotNil(t, out[0].Delivery)
	return out[0].Delivery
}
