package crontest

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/uid"
)

// A merge moves the source's executable definitions and run reports into the
// target, so a caller needs the target's own define and observe grants for
// whatever the source holds. The source's grants are not consulted for this.
func checkCronAccessMergeCaller(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	team, _, err := store.CreateTeam(ctx, "operators", "owner")
	require.NoError(t, err)
	_, err = store.SetTeamMembership(ctx, team.UID, "runtime", true, "owner")
	require.NoError(t, err)
	ordinary := db.CronAccessCheck{Actor: "runtime", Enforce: true}
	member := db.CronGrant{Mode: "teams", TeamUIDs: []string{team.UID}}
	nobody := db.CronGrant{Mode: "teams"}

	// pair returns an unrestricted source and a target with the given grants.
	pair := func(name string, define, observe db.CronGrant) (db.Project, db.Project) {
		source, err := store.CreateProject(ctx, name+"-source")
		require.NoError(t, err)
		target, err := store.CreateProject(ctx, name+"-target")
		require.NoError(t, err)
		policy, err := store.CronAccessPolicy(ctx, target.UID)
		require.NoError(t, err)
		policy.Define, policy.Observe = define, observe
		_, _, err = store.SetCronAccessPolicy(ctx, policy, "owner")
		require.NoError(t, err)
		return source, target
	}
	merge := func(source, target db.Project, access db.CronAccessCheck) error {
		_, err := store.MergeProjects(ctx, db.MergeProjectsParams{SourceProjectID: source.ID, TargetProjectID: target.ID, Actor: "runtime", Access: access})
		return err
	}
	denied := func(err error, grant string) {
		t.Helper()
		require.ErrorIs(t, err, db.ErrCronPermissionDenied)
		var permission *db.CronPermissionError
		require.True(t, errors.As(err, &permission))
		require.Equal(t, grant, permission.Grant)
	}
	stillThere := func(project db.Project) {
		t.Helper()
		got, err := store.ProjectByID(ctx, project.ID)
		require.NoError(t, err)
		require.Nil(t, got.DeletedAt, "a denied merge leaves the source in place")
	}

	// A standalone unarchived workflow needs the target's define grant.
	source, target := pair("workflow", nobody, nobody)
	workflow, _, err := store.PutCronWorkflow(ctx, db.PutCronWorkflow{
		ProjectID: source.ID,
		Name:      "standalone-workflow",
		Actor:     "owner",
		Definition: cron.WorkflowDefinition{
			Version: 1,
			Steps:   []cron.WorkflowStep{{Key: "step-a", Kind: "command", Command: "true"}},
		},
	})
	require.NoError(t, err)
	denied(merge(source, target, ordinary), "define")
	stillThere(source)
	workflows, err := store.ListCronWorkflows(ctx, db.CronList{ProjectID: source.ID})
	require.NoError(t, err)
	require.Len(t, workflows, 1, "a denied merge moves nothing")
	require.Equal(t, workflow.UID, workflows[0].UID)
	// The owner, and a caller that builds no check, are not constrained.
	require.NoError(t, merge(source, target, db.CronAccessCheck{}))

	// Define alone does not cover run reports; observe is the second grant.
	source, target = pair("reported", member, nobody)
	job, _ := dbtest.NativeFederationDefinitionsAs(t, store, source, "owner")
	runUID, err := uid.New()
	require.NoError(t, err)
	_, err = store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: source.ID, UID: runUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "running", Summary: cron.Summary{Version: 1}})
	require.NoError(t, err)
	denied(merge(source, target, ordinary), "observe")
	stillThere(source)
	policy, err := store.CronAccessPolicy(ctx, target.UID)
	require.NoError(t, err)
	policy.Observe = member
	_, _, err = store.SetCronAccessPolicy(ctx, policy, "owner")
	require.NoError(t, err)
	require.NoError(t, merge(source, target, ordinary))

	// With the grants on the target, the merge is allowed.
	source, target = pair("granted", member, member)
	dbtest.NativeFederationDefinitionsAs(t, store, source, "owner")
	require.NoError(t, merge(source, target, ordinary))

	// A source without executable content or run reports needs neither grant:
	// nothing, a live notify job, or only archived definitions.
	source, target = pair("empty", nobody, nobody)
	require.NoError(t, merge(source, target, ordinary))
	source, target = pair("notify", nobody, nobody)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "Example issue", Author: "runtime"})
	require.NoError(t, err)
	notify := cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "notify", Recipient: "runtime", Message: "Inspect"}, Issue: &cron.IssuePolicy{Kind: "existing", UID: issue.UID}, Overlap: "forbid", Catchup: "skip"}
	_, _, err = store.PutCronJob(ctx, db.PutCronJob{ProjectID: source.ID, Name: "notice", Actor: "runtime", Definition: notify})
	require.NoError(t, err)
	require.NoError(t, merge(source, target, ordinary))
	source, target = pair("archived", nobody, nobody)
	archivedJob, archivedWorkflow := dbtest.NativeFederationDefinitionsAs(t, store, source, "owner")
	_, _, err = store.PutCronJob(ctx, db.PutCronJob{UID: archivedJob.UID, ProjectID: source.ID, Name: archivedJob.Name, Actor: "owner", ExpectedEventUID: archivedJob.DefinitionEventUID, Definition: archivedJob.Definition, Deleted: true})
	require.NoError(t, err)
	_, _, err = store.PutCronWorkflow(ctx, db.PutCronWorkflow{UID: archivedWorkflow.UID, ProjectID: source.ID, Name: archivedWorkflow.Name, Actor: "owner", ExpectedEventUID: archivedWorkflow.DefinitionEventUID, Definition: archivedWorkflow.Definition, Deleted: true})
	require.NoError(t, err)
	require.NoError(t, merge(source, target, ordinary))
	return nil
}
