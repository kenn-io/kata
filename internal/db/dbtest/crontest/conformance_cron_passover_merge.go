package crontest

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

// Contract: merge carries each moved job's effective source cutoff to a
// target job cutoff, so occurrences discarded on the source never deliver
// from the target. An unreadable source cutoff refuses the merge.
func checkCronPassoverMerge(t *testing.T, _ db.Storage, b dbtest.Backend) error {
	for _, mode := range []string{"disabled", "closed parent", "persisted progress"} {
		t.Run(mode, func(t *testing.T) {
			s := b.Open(t)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			p, parent, job, progress := dbtest.RecurringFixture(t, s, "all")
			cutoff := progress.Anchor.Add(6 * time.Hour)
			dbtest.SeedPassover(t, s, p.ID, map[string]jsontext.Value{"cron.passover": passoverFixtureValue(t, cutoff)})
			if mode == "disabled" {
				def := job.Definition
				def.Enabled = false
				var err error
				job, _, err = s.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, UID: job.UID, ExpectedEventUID: job.DefinitionEventUID, Name: job.Name, Actor: "operator", Definition: def})
				require.NoError(t, err)
			}
			if mode == "closed parent" {
				_, _, _, err := s.CloseIssue(t.Context(), parent.ID, "done", "operator", "Commitment is paused", nil)
				require.NoError(t, err)
			}
			_, err := s.DispatchRecurringCron(t.Context(), db.DispatchRecurringCronIn{ProjectID: p.ID, JobUID: job.UID, ExpectedEventUID: job.DefinitionEventUID, Now: cutoff})
			require.NoError(t, err)
			target, err := s.CreateProject(t.Context(), "merge-target")
			require.NoError(t, err)
			merged, err := s.MergeProjects(t.Context(), db.MergeProjectsParams{SourceProjectID: p.ID, TargetProjectID: target.ID, Actor: "operator"})
			require.NoError(t, err)
			require.NotNil(t, merged.MetadataEvent, "the carried cutoff is an event subscribers can receive")
			require.Equal(t, "project.metadata_updated", merged.MetadataEvent.Type)
			require.Equal(t, target.ID, merged.MetadataEvent.ProjectID)
			require.Less(t, merged.MetadataEvent.ID, merged.Event.ID, "the cutoff commits before the merge event")
			target, err = s.ProjectByID(t.Context(), target.ID)
			require.NoError(t, err)
			carried := db.CronPassoverFromMetadata(target.Metadata, job.UID)
			require.NotNil(t, carried)
			require.Equal(t, db.CronPassoverState{Through: cutoff, Scope: "job"}, *carried)
			if mode == "disabled" {
				resumed, err := s.ResumeCronJob(t.Context(), db.ResumeCronJobIn{ProjectID: target.ID, UID: job.UID, ExpectedEventUID: job.DefinitionEventUID, Actor: "operator"})
				require.NoError(t, err)
				job = resumed.Job
			}
			if mode == "closed parent" {
				_, _, _, err := s.ReopenIssue(t.Context(), parent.ID, "operator")
				require.NoError(t, err)
			}
			_, err = s.DispatchRecurringCron(t.Context(), db.DispatchRecurringCronIn{ProjectID: target.ID, JobUID: job.UID, ExpectedEventUID: job.DefinitionEventUID, Now: cutoff})
			require.NoError(t, err)
			children, err := s.ChildrenOfIssue(t.Context(), parent.ID)
			require.NoError(t, err)
			require.Empty(t, children, "discarded occurrences stay discarded after merge")
		})
	}
	for _, projectWide := range []bool{false, true} {
		t.Run(fmt.Sprintf("invalid source cutoff/project_wide_%t", projectWide), func(t *testing.T) {
			s := b.Open(t)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			p, _, job, _ := dbtest.RecurringFixture(t, s, "all")
			key := "cron.passover." + job.UID
			if projectWide {
				key = "cron.passover"
			}
			dbtest.SeedPassover(t, s, p.ID, map[string]jsontext.Value{key: jsontext.Value(`{"version":1}`)})
			target, err := s.CreateProject(t.Context(), "merge-target")
			require.NoError(t, err)
			_, err = s.MergeProjects(t.Context(), db.MergeProjectsParams{SourceProjectID: p.ID, TargetProjectID: target.ID, Actor: "operator"})
			require.ErrorIs(t, err, db.ErrProjectMergeCronPassover)
			refused, ok := errors.AsType[*db.CronPassoverMergeError](err)
			require.True(t, ok)
			require.Equal(t, db.CronPassoverMergeError{SourceProject: p.Name, JobUID: job.UID, ProjectWide: projectWide}, *refused, "the refusal names the cutoff to repair")
			moved, err := s.CronJob(t.Context(), p.ID, job.UID)
			require.NoError(t, err, "a refused merge leaves the job on its source")
			require.Equal(t, p.ID, moved.ProjectID)
		})
	}
	// Contract: a source's cron pause does not move, so a merge that would start
	// its enabled jobs in an unpaused target is refused and changes nothing.
	for _, tc := range []struct {
		name                  string
		enabled, targetPaused bool
		refused               bool
	}{
		{name: "enabled job", enabled: true, refused: true},
		{name: "disabled job"},
		{name: "enabled job into paused target", enabled: true, targetPaused: true},
	} {
		t.Run("paused source/"+tc.name, func(t *testing.T) {
			s := b.Open(t)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			p, _, job, _ := dbtest.RecurringFixture(t, s, "all")
			if !tc.enabled {
				def := job.Definition
				def.Enabled = false
				_, _, err := s.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, UID: job.UID, ExpectedEventUID: job.DefinitionEventUID, Name: job.Name, Actor: "operator", Definition: def})
				require.NoError(t, err)
			}
			target, err := s.CreateProject(t.Context(), "merge-target")
			require.NoError(t, err)
			paused := []int64{p.ID}
			if tc.targetPaused {
				paused = append(paused, target.ID)
			}
			for _, id := range paused {
				_, err := s.SetCronProjectPause(t.Context(), db.SetCronProjectPauseIn{ProjectID: id, Actor: "operator", Paused: true})
				require.NoError(t, err)
			}
			_, err = s.MergeProjects(t.Context(), db.MergeProjectsParams{SourceProjectID: p.ID, TargetProjectID: target.ID, Actor: "operator"})
			if !tc.refused {
				require.NoError(t, err)
				return
			}
			refused, ok := errors.AsType[*db.CronPauseMergeError](err)
			require.True(t, ok, "got %v", err)
			require.Equal(t, db.CronPauseMergeError{SourceProject: p.Name, TargetProject: target.Name}, *refused)
			source, err := s.ProjectByID(t.Context(), p.ID)
			require.NoError(t, err, "a refused merge keeps the source")
			require.NotNil(t, db.CronProjectPauseFromMetadata(source.Metadata), "a refused merge keeps the pause")
			_, err = s.CronJob(t.Context(), p.ID, job.UID)
			require.NoError(t, err, "a refused merge leaves the job on its source")
		})
	}
	return nil
}
