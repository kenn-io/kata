package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
	"pgregory.net/rapid"
)

// cronRapidChecks serializes every use of the process-wide rapid.checks flag,
// since conformance scenarios run in parallel.
var cronRapidChecks sync.Mutex

func checkCronRapidCases(t *testing.T, cases int, property func(*rapid.T)) {
	t.Helper()
	cronRapidChecks.Lock()
	defer cronRapidChecks.Unlock()
	checks := flag.Lookup("rapid.checks")
	require.NotNil(t, checks, "rapid checks flag is registered")
	previous := checks.Value.String()
	require.NoError(t, flag.Set(checks.Name, fmt.Sprint(cases)))
	defer func() { require.NoError(t, flag.Set(checks.Name, previous)) }()
	rapid.Check(t, property)
}

type cronTallyFixture struct {
	store    db.Storage
	project  db.Project
	job      db.CronJob
	workflow db.CronWorkflow
	before   time.Time
	q        interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}
}

func newCronTallyFixture(ctx context.Context, t require.TestingT, store db.Storage) cronTallyFixture {
	id, err := uid.New()
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "tally-"+id)
	require.NoError(t, err)
	definition, err := cron.ParseJob([]byte(`{"version":1,"kind":"job","trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"Review"},"issue":{"kind":"per-run","title":"Review"},"overlap":"forbid","catchup":"skip"}`))
	require.NoError(t, err)
	job, _, err := store.PutCronJob(ctx, db.PutCronJob{UID: id, ProjectID: project.ID, Name: "Review", Actor: "operator", Definition: definition})
	require.NoError(t, err)
	workflow, _, err := store.PutCronWorkflow(ctx, db.PutCronWorkflow{UID: id, ProjectID: project.ID, Name: "Workflow", Actor: "operator", Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "review", Kind: "command", Command: "true"}}}})
	require.NoError(t, err)
	return cronTallyFixture{store: store, project: project, job: job, workflow: workflow, before: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), q: store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})}
}

func (f cronTallyFixture) add(ctx context.Context, t require.TestingT, kind, status string, created time.Time, id string) db.CronRun {
	if id == "" {
		var err error
		id, err = uid.New()
		require.NoError(t, err)
	}
	in := db.ObserveCronRun{UID: id, ProjectID: f.project.ID, Actor: "operator", Status: status, Summary: cron.Summary{Version: 1}, WorkflowUID: &f.workflow.UID, WorkflowDefinitionEventUID: &f.workflow.DefinitionEventUID}
	if kind == "job" {
		in.JobUID, in.DefinitionEventUID = &f.job.UID, &f.job.DefinitionEventUID
	}
	if status == "skipped" {
		in.EndedAt = &created
	}
	result, err := f.store.ObserveCronRun(ctx, in)
	require.NoError(t, err)
	_, err = f.q.ExecContext(ctx, `UPDATE cron_runs SET created_at=$1,updated_at=$2 WHERE uid=$3`, created.Format(db.CronRunCreatedAtFormat), created.Format(time.RFC3339Nano), id)
	require.NoError(t, err)
	return result.Run.CronRun
}

func (f cronTallyFixture) seed(ctx context.Context, t require.TestingT, entry db.CronTallyEntry) {
	value := db.CronTallyValue{Version: 1, Groups: map[string]db.CronTallyEntry{entry.Kind: entry}}
	raw, err := json.Marshal(map[string]any{db.CronTallyPrefix + entry.UID: value, "ordinary": "preserved"}, json.Deterministic(true))
	require.NoError(t, err)
	_, err = f.q.ExecContext(ctx, `UPDATE projects SET metadata=$1 WHERE id=$2`, string(raw), f.project.ID)
	require.NoError(t, err)
}

// Contract: final selected statuses accumulate once in the prune transaction;
// previews, empty batches and failed transactions leave the entire state alone.
func checkCronRunTally(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	f := newCronTallyFixture(ctx, t, store)
	old := f.before.Add(-time.Hour)
	first := f.add(ctx, t, "job", "succeeded", old, "")
	f.add(ctx, t, "job", "failed", old.Add(time.Second), "")
	f.add(ctx, t, "workflow", "unknown", old.Add(2*time.Second), "")
	for _, kind := range []string{"job", "workflow"} {
		f.add(ctx, t, kind, "running", f.before.Add(-time.Minute), "")
	}
	before, err := store.ProjectByID(ctx, f.project.ID)
	require.NoError(t, err)
	in := db.PruneCronRuns{ProjectID: f.project.ID, Actor: "operator", Before: f.before, Keep: 1, DryRun: true}
	preview, err := store.PruneCronRuns(ctx, in)
	require.NoError(t, err)
	require.Equal(t, 3, preview.Pruned)
	require.Zero(t, preview.MetadataEvent.ID)
	project, err := store.ProjectByID(ctx, f.project.ID)
	require.NoError(t, err)
	require.Equal(t, before.Metadata, project.Metadata)
	require.Equal(t, before.Revision, project.Revision)
	in.DryRun = false
	pruned, err := store.PruneCronRuns(ctx, in)
	require.NoError(t, err)
	require.Equal(t, "project.metadata_updated", pruned.MetadataEvent.Type)
	require.Equal(t, "operator", pruned.MetadataEvent.Actor)
	require.Greater(t, pruned.ResetAfterEventID, pruned.MetadataEvent.ID)
	project, err = store.ProjectByID(ctx, f.project.ID)
	require.NoError(t, err)
	require.Equal(t, before.Revision+1, project.Revision)
	counts, err := store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: f.project.ID})
	require.NoError(t, err)
	require.Len(t, counts.Groups, 2)
	require.Equal(t, db.CronTallyCounts{Succeeded: 1, Failed: 1}, *counts.Groups[0].PrunedSinceTracking)
	require.Equal(t, db.CronTallyCounts{Unknown: 1}, *counts.Groups[1].PrunedSinceTracking)
	for _, group := range counts.Groups {
		require.Equal(t, db.CronRunRetainedCounts{Running: 1}, group.Retained)
		require.NotNil(t, group.CoverageStartedAt)
	}
	empty, err := store.PruneCronRuns(ctx, in)
	require.NoError(t, err)
	require.Zero(t, empty.MetadataEvent.ID)
	afterEmpty, err := store.ProjectByID(ctx, f.project.ID)
	require.NoError(t, err)
	require.Equal(t, project, afterEmpty)
	// The observation dedup evidence was pruned. Reaccepting the UID and
	// pruning a different final status records another action, not a distinct UID.
	f.add(ctx, t, "job", "failed", old, first.UID)
	_, err = store.PruneCronRuns(ctx, in)
	require.NoError(t, err)
	counts, err = store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: f.project.ID, JobUID: f.job.UID})
	require.NoError(t, err)
	require.Equal(t, db.CronTallyCounts{Succeeded: 1, Failed: 2}, *counts.Groups[0].PrunedSinceTracking)
	// A backward wall clock cannot invert coverage or last-prune timestamps.
	project, err = store.ProjectByID(ctx, f.project.ID)
	require.NoError(t, err)
	values, err := db.DecodeCronTallies(project.Metadata)
	require.NoError(t, err)
	entry := values[f.job.UID].Groups["job"]
	entry.LastPrunedAt = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	f.seed(ctx, t, entry)
	f.add(ctx, t, "job", "cancelled", old, "")
	_, err = store.PruneCronRuns(ctx, in)
	require.NoError(t, err)
	counts, err = store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: f.project.ID, JobUID: f.job.UID})
	require.NoError(t, err)
	require.True(t, counts.Groups[0].LastPrunedAt.Equal(entry.LastPrunedAt))
	require.True(t, counts.Groups[0].CoverageStartedAt.Equal(entry.CoverageStartedAt))
	// Preview and execution reject overflow without committing any changes.
	entry.Counts.Failed = math.MaxInt64
	f.seed(ctx, t, entry)
	overflowRun := f.add(ctx, t, "job", "failed", old, "")
	before, err = store.ProjectByID(ctx, f.project.ID)
	require.NoError(t, err)
	eventsBefore, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: f.project.ID})
	require.NoError(t, err)
	resetBefore, err := store.PurgeResetCheck(ctx, 0, f.project.ID)
	require.NoError(t, err)
	overflowPreview := in
	overflowPreview.DryRun = true
	_, err = store.PruneCronRuns(ctx, overflowPreview)
	require.ErrorContains(t, err, "cron tally: failed count overflow for job "+f.job.UID, "preview must reject tally overflow just like execution")
	_, err = store.PruneCronRuns(ctx, in)
	require.ErrorContains(t, err, "cron tally: failed count overflow for job "+f.job.UID)
	project, err = store.ProjectByID(ctx, f.project.ID)
	require.NoError(t, err)
	require.Equal(t, before, project)
	_, err = store.CronRun(ctx, f.project.ID, overflowRun.UID)
	require.NoError(t, err)
	eventsAfter, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: f.project.ID})
	require.NoError(t, err)
	require.Equal(t, eventsBefore, eventsAfter)
	resetAfter, err := store.PurgeResetCheck(ctx, 0, f.project.ID)
	require.NoError(t, err)
	require.Equal(t, resetBefore, resetAfter)
	return nil
}

// The independent model retains an observation list and action counters. It
// never derives expected counts from production preview/metadata/fold helpers.
func checkCronRunTallyModel(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	checkCronRapidCases(t, 80, func(ht *rapid.T) {
		f := newCronTallyFixture(ctx, ht, store)
		data := rapid.SliceOf(rapid.IntRange(0, 7)).Draw(ht, "run values")
		if len(data) > 16 {
			data = data[:16]
		}
		if len(data) == 0 {
			data = []int{0}
		}
		limit := rapid.IntRange(1, 5).Draw(ht, "prune limit")
		statuses := []string{"succeeded", "failed", "cancelled", "unknown"}
		for i, value := range data {
			kind := "job"
			if value >= 4 {
				kind = "workflow"
			}
			f.add(ctx, ht, kind, statuses[value%4], f.before.Add(time.Duration(i-100)*time.Second), "")
		}
		for _, kind := range []string{"job", "workflow"} {
			f.add(ctx, ht, kind, "running", f.before.Add(-time.Second), "")
		}
		actions := [2][4]int64{}
		oldest := [2]*time.Time{}
		newest := [2]*time.Time{}
		for removed := 0; removed < len(data); {
			end := min(removed+limit, len(data))
			for i, value := range data[removed:end] {
				actions[value/4][value%4]++
				at := f.before.Add(time.Duration(removed+i-100) * time.Second)
				if oldest[value/4] == nil {
					oldest[value/4] = &at
				}
				newest[value/4] = &at
			}
			result, err := store.PruneCronRuns(ctx, db.PruneCronRuns{ProjectID: f.project.ID, Actor: "operator", Before: f.before, Keep: 1, Limit: limit})
			require.NoError(ht, err)
			require.Equal(ht, end-removed, result.Pruned)
			retained := [2][4]int64{}
			for _, value := range data[end:] {
				retained[value/4][value%4]++
			}
			counts, err := store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: f.project.ID})
			require.NoError(ht, err)
			require.Len(ht, counts.Groups, 2)
			for i, group := range counts.Groups {
				require.Equal(ht, [4]int64{group.PrunedSinceTracking.Succeeded, group.PrunedSinceTracking.Failed, group.PrunedSinceTracking.Cancelled, group.PrunedSinceTracking.Unknown}, actions[i])
				require.Equal(ht, db.CronRunRetainedCounts{Running: 1, Succeeded: retained[i][0], Failed: retained[i][1], Cancelled: retained[i][2], Unknown: retained[i][3]}, group.Retained)
				if actions[i] != [4]int64{} {
					require.NotNil(ht, group.CoverageStartedAt)
					require.True(ht, group.OldestCreatedAt.Equal(*oldest[i]))
					require.True(ht, group.NewestCreatedAt.Equal(*newest[i]))
				} else {
					require.Nil(ht, group.CoverageStartedAt)
				}
			}
			removed = end
		}
	})
	return nil
}

func checkCronRunCounts(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	f := newCronTallyFixture(ctx, t, store)
	counts, err := store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: f.project.ID})
	require.NoError(t, err)
	require.Empty(t, counts.Groups, "definitions without runs/tallies are not enumerated")
	for i, status := range []string{"running", "succeeded", "failed", "cancelled", "unknown", "skipped"} {
		f.add(ctx, t, "job", status, f.before.Add(time.Duration(i-10)*time.Minute), "")
	}
	f.add(ctx, t, "workflow", "failed", f.before.Add(-time.Minute), "")
	// Workflow membership is not the workflow aggregate identity.
	counts, err = store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: f.project.ID, WorkflowUID: f.workflow.UID})
	require.NoError(t, err)
	require.Len(t, counts.Groups, 1)
	require.Equal(t, "workflow", counts.Groups[0].Kind)
	require.Equal(t, db.CronRunRetainedCounts{Failed: 1}, counts.Groups[0].Retained)
	require.Nil(t, counts.Groups[0].CoverageStartedAt)
	counts, err = store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: f.project.ID, JobUID: f.job.UID})
	require.NoError(t, err)
	require.Equal(t, db.CronRunRetainedCounts{Running: 1, Succeeded: 1, Failed: 1, Cancelled: 1, Unknown: 1, Skipped: 1}, counts.Groups[0].Retained)
	counts, err = store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: f.project.ID})
	require.NoError(t, err)
	require.Len(t, counts.Groups, 2, "unfiltered counts include the skipped run's group")
	_, err = f.q.ExecContext(ctx, `UPDATE cron_jobs SET deleted_at=$1 WHERE uid=$2`, f.before.Format(time.RFC3339Nano), f.job.UID)
	require.NoError(t, err)
	counts, err = store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: f.project.ID, JobUID: f.job.UID})
	require.NoError(t, err)
	require.Equal(t, "Review", counts.Groups[0].Name, "tombstones still name retained evidence")
	_, err = store.CronRunCounts(db.WithAuthorizedProjects(ctx, []string{}), db.CronRunCountsQuery{ProjectID: f.project.ID})
	require.ErrorIs(t, err, db.ErrNotFound)
	denied := errors.New("project access denied")
	_, err = store.CronRunCounts(db.WithProjectAccessSnapshotCheck(ctx, func(context.Context, db.Transaction, string) error { return denied }), db.CronRunCountsQuery{ProjectID: f.project.ID})
	require.ErrorIs(t, err, denied)
	checkCronRunCountsSnapshotAuthorization(t, store, f.project)
	_, err = store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: f.project.ID, JobUID: f.job.UID, WorkflowUID: f.workflow.UID})
	require.Error(t, err)
	_, err = store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: f.project.ID, JobUID: "invalid"})
	require.Error(t, err)
	missing, err := uid.New()
	require.NoError(t, err)
	counts, err = store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: f.project.ID, JobUID: missing})
	require.NoError(t, err)
	require.Empty(t, counts.Groups)
	_, err = store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: -1})
	require.ErrorIs(t, err, db.ErrNotFound)
	entry := db.CronTallyEntry{Kind: "job", UID: missing, CoverageStartedAt: f.before, LastPrunedAt: f.before.Add(time.Hour), OldestCreatedAt: f.before.Add(-time.Hour), NewestCreatedAt: f.before, Counts: db.CronTallyCounts{Succeeded: 9007199254740993}}
	f.seed(ctx, t, entry)
	counts, err = store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: f.project.ID, JobUID: missing})
	require.NoError(t, err)
	require.Len(t, counts.Groups, 1)
	require.Empty(t, counts.Groups[0].Name)
	require.Zero(t, counts.Groups[0].Retained)
	require.Equal(t, int64(9007199254740993), counts.Groups[0].PrunedSinceTracking.Succeeded)
	raw, err := json.Marshal(counts)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"succeeded":9007199254740993`)
	// An opaque sibling does not prevent counts for a different group.
	_, err = f.q.ExecContext(ctx, `UPDATE projects SET metadata=$1 WHERE id=$2`, fmt.Sprintf(`{%q:null}`, db.CronTallyPrefix+missing), f.project.ID)
	require.NoError(t, err)
	_, err = store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: f.project.ID, JobUID: f.job.UID})
	require.NoError(t, err)
	return nil
}

func checkCronRunCountsSnapshotAuthorization(t *testing.T, store db.Storage, project db.Project) {
	t.Helper()
	ctx := t.Context()
	const actor = "cron-counts-reader"
	_, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "cron-counts-reader-token", Actor: actor, AdminActor: db.BootstrapActor})
	require.NoError(t, err)
	// An anonymous snapshot may read unrestricted policy but never team policy.
	anonymous := db.WithProjectAccessSnapshotCheck(ctx, func(checkCtx context.Context, tx db.Transaction, projectUID string) error {
		return store.ProjectAccessSnapshotCheck("", []string{projectUID})(checkCtx, tx)
	})
	_, err = store.CronRunCounts(anonymous, db.CronRunCountsQuery{ProjectID: project.ID})
	require.NoError(t, err)
	team, _, err := store.CreateTeam(ctx, "cron-counts-readers", db.BootstrapActor)
	require.NoError(t, err)
	checkCronRapidCases(t, 64, func(ht *rapid.T) {
		scope := rapid.IntRange(0, 2).Draw(ht, "authorization scope") // owner, empty, or one admitted project
		public := rapid.Bool().Draw(ht, "public visibility")
		member := rapid.Bool().Draw(ht, "team membership")
		validActor := rapid.Bool().Draw(ht, "valid actor")
		visibility, teamUIDs := "teams", []string{team.UID}
		if public {
			visibility, teamUIDs = "all", nil
		}
		_, _, err := store.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{ProjectUID: project.UID, Visibility: visibility, TeamUIDs: teamUIDs}, db.BootstrapActor)
		require.NoError(ht, err)
		_, err = store.SetTeamMembership(ctx, team.UID, actor, member, db.BootstrapActor)
		require.NoError(ht, err)

		readCtx := ctx
		switch scope {
		case 0:
			readCtx = db.WithAuthorizedProjects(readCtx, nil)
		case 1:
			readCtx = db.WithAuthorizedProjects(readCtx, []string{})
		case 2:
			readCtx = db.WithAuthorizedProjects(readCtx, []string{project.UID})
			checkActor := actor
			if !validActor {
				checkActor = db.BootstrapActor
			}
			readCtx = db.WithProjectAccessSnapshotCheck(readCtx, func(checkCtx context.Context, tx db.Transaction, projectUID string) error {
				return store.ProjectAccessSnapshotCheck(checkActor, []string{projectUID})(checkCtx, tx)
			})
		}
		_, anonymousErr := store.CronRunCounts(anonymous, db.CronRunCountsQuery{ProjectID: project.ID})
		if public {
			require.NoError(ht, anonymousErr)
		} else {
			require.ErrorIs(ht, anonymousErr, db.ErrNotFound)
		}
		_, err = store.CronRunCounts(readCtx, db.CronRunCountsQuery{ProjectID: project.ID})
		allowed := scope == 0 || (scope == 2 && validActor && (public || member))
		if allowed {
			require.NoError(ht, err)
		} else {
			require.ErrorIs(ht, err, db.ErrNotFound)
		}
	})
}

func checkCronRunCountsSnapshot(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	f := newCronTallyFixture(ctx, t, store)
	f.add(ctx, t, "job", "failed", f.before.Add(-time.Hour), "")
	f.add(ctx, t, "job", "running", f.before.Add(-time.Minute), "")
	// The normal transaction authorization callback sits between reading the
	// metadata document and its retained aggregates. Commit a real writer there
	// to distinguish a stable snapshot from independently consistent queries.
	staged := false
	readCtx := db.WithProjectAccessSnapshotCheck(ctx, func(_ context.Context, _ db.Transaction, projectUID string) error {
		require.Equal(t, f.project.UID, projectUID)
		result, err := store.PruneCronRuns(ctx, db.PruneCronRuns{ProjectID: f.project.ID, Actor: "operator", Before: f.before, Keep: 1})
		require.NoError(t, err)
		require.Equal(t, 1, result.Pruned)
		staged = true
		return nil
	})
	counts, err := store.CronRunCounts(readCtx, db.CronRunCountsQuery{ProjectID: f.project.ID})
	require.NoError(t, err)
	require.True(t, staged)
	require.Len(t, counts.Groups, 1)
	require.Equal(t, db.CronRunRetainedCounts{Running: 1, Failed: 1}, counts.Groups[0].Retained)
	require.Zero(t, *counts.Groups[0].PrunedSinceTracking)
	require.Nil(t, counts.Groups[0].CoverageStartedAt)
	counts, err = store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: f.project.ID})
	require.NoError(t, err)
	require.Equal(t, db.CronRunRetainedCounts{Running: 1}, counts.Groups[0].Retained)
	require.Equal(t, db.CronTallyCounts{Failed: 1}, *counts.Groups[0].PrunedSinceTracking)
	return nil
}

func checkCronRunTallyConcurrent(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	f := newCronTallyFixture(ctx, t, store)
	for i := range 4 {
		f.add(ctx, t, "job", "succeeded", f.before.Add(time.Duration(i-10)*time.Minute), "")
	}
	f.add(ctx, t, "job", "running", f.before.Add(-time.Minute), "")
	type outcome struct {
		result db.CronRunPruneResult
		err    error
	}
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			result, err := store.PruneCronRuns(ctx, db.PruneCronRuns{ProjectID: f.project.ID, Actor: "operator", Before: f.before, Keep: 1, Limit: 2})
			results <- outcome{result, err}
		}()
	}
	for range 2 {
		result := <-results
		require.NoError(t, result.err)
		require.Equal(t, 2, result.result.Pruned)
	}
	counts, err := store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: f.project.ID})
	require.NoError(t, err)
	require.Equal(t, db.CronTallyCounts{Succeeded: 4}, *counts.Groups[0].PrunedSinceTracking)
	require.Equal(t, db.CronRunRetainedCounts{Running: 1}, counts.Groups[0].Retained)
	return nil
}

// Contract: an ordinary project patch changes area and leaves a stored legacy
// custom tally key byte-identical.
func checkCronTallyLegacyMetadataPatch(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	id, err := uid.New()
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "legacy-tally-"+id)
	require.NoError(t, err)
	q := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = q.ExecContext(ctx, `UPDATE projects SET metadata=$1 WHERE id=$2`, `{"cron.tally.external":3}`, project.ID)
	require.NoError(t, err)
	out, err := store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{ProjectID: project.ID, Actor: "operator", Patch: map[string]jsontext.Value{"area": jsontext.Value(`"ops"`)}})
	require.NoError(t, err)
	require.True(t, out.Changed)
	project, err = store.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	var raw map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(project.Metadata), &raw))
	require.Equal(t, map[string]jsontext.Value{"area": jsontext.Value(`"ops"`), "cron.tally.external": jsontext.Value(`3`)}, raw)
	return nil
}

// A writable replica refuses opaque tally cleanup before adding an event
// that the authority would reject. Other project metadata can still sync.
func checkCronTallyReplicaMetadataPatch(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "tally-replica")
	require.NoError(t, err)
	binding, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, Enabled: true, PushEnabled: true,
		HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: project.UID, Actor: "operator",
	})
	require.NoError(t, err)
	q := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = q.ExecContext(ctx, `UPDATE projects SET metadata=$1 WHERE id=$2`, `{"cron.tally.external":3}`, project.ID)
	require.NoError(t, err)
	cursor, err := store.MaxEventID(ctx)
	require.NoError(t, err)

	_, err = store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID: project.ID, Actor: "operator",
		Patch: map[string]jsontext.Value{"cron.tally.external": jsontext.Value(`null`)},
	})
	require.ErrorContains(t, err, "remove the key on the project authority")
	current, err := store.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, project.Revision, current.Revision)
	require.JSONEq(t, `{"cron.tally.external":3}`, string(current.Metadata))

	out, err := store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID: project.ID, Actor: "operator",
		Patch: map[string]jsontext.Value{"area": jsontext.Value(`"ops"`)},
	})
	require.NoError(t, err)
	require.True(t, out.Changed)
	pending, err := store.PendingFederationPushEvents(ctx, project.ID, store.InstanceUID(), cursor, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, out.Event.UID, pending[0].UID)

	// A disabled binding leaves local prune authority with this daemon.
	binding.Enabled = false
	binding.PushEnabled = false
	_, err = store.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	out, err = store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID: project.ID, Actor: "operator",
		Patch: map[string]jsontext.Value{"cron.tally.external": jsontext.Value(`null`)},
	})
	require.NoError(t, err)
	require.True(t, out.Changed)
	require.JSONEq(t, `{"area":"ops"}`, string(out.Project.Metadata))
	return nil
}

// An occupied tally key blocks only its own aggregate, even across a limited
// batch; other groups still commit their recorded counts. The authority can
// clear an imported null value and the cleanup replays as a deletion.
func checkCronTallyOccupiedGroup(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	f := newCronTallyFixture(ctx, t, store)
	otherID, err := uid.New()
	require.NoError(t, err)
	other, _, err := store.PutCronJob(ctx, db.PutCronJob{UID: otherID, ProjectID: f.project.ID, Name: "Other", Actor: "operator", Definition: f.job.Definition})
	require.NoError(t, err)
	old := f.before.Add(-2 * time.Hour)
	f.add(ctx, t, "job", "succeeded", old, "")
	f.add(ctx, t, "job", "running", old.Add(time.Second), "")
	for i, status := range []string{"failed", "running"} {
		id, err := uid.New()
		require.NoError(t, err)
		_, err = store.ObserveCronRun(ctx, db.ObserveCronRun{UID: id, ProjectID: f.project.ID, Actor: "operator", JobUID: &other.UID, DefinitionEventUID: &other.DefinitionEventUID, Status: status, Summary: cron.Summary{Version: 1}})
		require.NoError(t, err)
		at := old.Add(time.Duration(i+2) * time.Second)
		_, err = f.q.ExecContext(ctx, `UPDATE cron_runs SET created_at=$1,updated_at=$2 WHERE uid=$3`, at.Format(db.CronRunCreatedAtFormat), at.Format(time.RFC3339Nano), id)
		require.NoError(t, err)
	}
	key := db.CronTallyPrefix + f.job.UID
	occupied := fmt.Sprintf(`{%q:null}`, key)
	_, err = f.q.ExecContext(ctx, `UPDATE projects SET metadata=$1 WHERE id=$2`, occupied, f.project.ID)
	require.NoError(t, err)
	in := db.PruneCronRuns{ProjectID: f.project.ID, Actor: "operator", Before: f.before, Keep: 1, Limit: 1, DryRun: true}
	preview, err := store.PruneCronRuns(ctx, in)
	require.NoError(t, err)
	require.Equal(t, 1, preview.Pruned)
	require.Equal(t, []db.CronRunPruneSkippedGroup{{Kind: "job", UID: f.job.UID, Reason: "key occupied"}}, preview.SkippedGroups)
	in.DryRun = false
	applied, err := store.PruneCronRuns(ctx, in)
	require.NoError(t, err)
	require.Equal(t, preview.Groups, applied.Groups)
	require.Equal(t, preview.SkippedGroups, applied.SkippedGroups)
	current, err := store.ProjectByID(ctx, f.project.ID)
	require.NoError(t, err)
	require.Contains(t, string(current.Metadata), fmt.Sprintf(`%q:null`, key))
	counts, err := store.CronRunCounts(ctx, db.CronRunCountsQuery{ProjectID: f.project.ID})
	require.NoError(t, err)
	require.Len(t, counts.Groups, 3)
	for _, group := range counts.Groups {
		if group.UID == f.job.UID {
			require.True(t, group.CountsUnavailable)
			require.Nil(t, group.PrunedSinceTracking)
		} else {
			require.Equal(t, int64(1), group.PrunedSinceTracking.Failed)
		}
	}
	cleared, err := store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID: f.project.ID, Actor: "operator",
		Patch: map[string]jsontext.Value{key: jsontext.Value(`null`)},
	})
	require.NoError(t, err)
	require.True(t, cleared.Changed)
	require.NotContains(t, string(cleared.Project.Metadata), key)
	require.NoError(t, db.ValidateCronTallyEvent(db.RemoteEvent{Type: cleared.Event.Type, Payload: jsontext.Value(cleared.Event.Payload)}))
	replayed := db.FoldEvents([]db.FoldEvent{
		{Type: "project.federation_enabled", ProjectUID: f.project.UID, Payload: jsontext.Value(fmt.Sprintf(`{"metadata":%s}`, current.Metadata))},
		{Type: cleared.Event.Type, ProjectUID: f.project.UID, HLCPhysicalMS: cleared.Event.HLCPhysicalMS, Payload: jsontext.Value(cleared.Event.Payload)},
	})
	require.JSONEq(t, string(cleared.Project.Metadata), string(replayed.ProjectMetadata[f.project.UID]))
	in.DryRun = true
	recovered, err := store.PruneCronRuns(ctx, in)
	require.NoError(t, err)
	require.Equal(t, 1, recovered.Pruned)
	require.Empty(t, recovered.SkippedGroups)

	return nil
}
