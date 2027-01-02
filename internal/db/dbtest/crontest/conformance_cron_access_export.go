package crontest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

// An owner backup reads jobs and their local cron policy from one snapshot.
// A restricted project merged away after the snapshot began must still carry
// its policy, so a restore cannot turn its jobs into unrestricted ones.
func checkCronAccessExportSnapshot(t *testing.T, source db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()
	snapshotter, ok := source.(interface {
		BeginExportSnapshot(context.Context) (db.Storage, func() error, error)
	})
	require.True(t, ok, "backend has no export snapshot")
	restricted, err := source.CreateProject(ctx, "snapshot-restricted")
	require.NoError(t, err)
	target, err := source.CreateProject(ctx, "snapshot-target")
	require.NoError(t, err)
	team, _, err := source.CreateTeam(ctx, "operators", "owner")
	require.NoError(t, err)
	job, _ := dbtest.NativeFederationDefinitions(t, source, restricted)
	grants := db.ProjectCronAccessPolicy{Define: db.CronGrant{Mode: "teams", TeamUIDs: []string{team.UID}}, Observe: db.CronGrant{Mode: "teams"}}
	grants.ProjectUID = restricted.UID
	policy, _, err := source.SetCronAccessPolicy(ctx, grants, "owner")
	require.NoError(t, err)
	// A merge may not widen access, so the target holds the same grants.
	grants.ProjectUID = target.UID
	_, _, err = source.SetCronAccessPolicy(ctx, grants, "owner")
	require.NoError(t, err)

	snapshot, release, err := snapshotter.BeginExportSnapshot(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, release()) }()
	// The export reads jobs first; this pins the snapshot before the merge.
	records, err := dbtest.CollectImportRecords(ctx, snapshot, db.ExportFilter{IncludeDeleted: true})
	require.NoError(t, err)
	_, err = source.MergeProjects(ctx, db.MergeProjectsParams{SourceProjectID: restricted.ID, TargetProjectID: target.ID, Actor: "owner"})
	require.NoError(t, err)
	for record, err := range source.ExportProjectAccess(ctx) {
		require.NoError(t, err)
		if live, ok := record.(*db.ProjectCronAccessPolicy); ok {
			require.NotEqual(t, restricted.UID, live.ProjectUID, "the merge dropped the live policy")
		}
	}

	for record, err := range snapshot.ExportProjectAccess(ctx) {
		require.NoError(t, err)
		records = append(records, record)
	}
	restored := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, restored.Close()) })
	require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
	got, err := restored.CronAccessPolicy(ctx, restricted.UID)
	require.NoError(t, err)
	require.Equal(t, policy, got, "the snapshot's policy survives restoration")
	restoredProject, err := restored.ProjectByUID(ctx, restricted.UID)
	require.NoError(t, err)
	_, err = restored.CronJob(ctx, restoredProject.ID, job.UID)
	require.NoError(t, err)
	return nil
}
