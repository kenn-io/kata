package projecttest

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// Contract: a project merge keeps the source's metadata. The target takes over
// each key it lacks, keeps its own value for a key both have, and never
// inherits the source's cron pause. A refused merge changes neither project.
func checkProjectMergeMetadata(t *testing.T, s db.Storage) error {
	ctx := t.Context()
	source, err := s.CreateProject(ctx, "metadata-source")
	require.NoError(t, err)
	target, err := s.CreateProject(ctx, "metadata-target")
	require.NoError(t, err)
	taken, err := s.CreateProject(ctx, "metadata-taken")
	require.NoError(t, err)
	patch := func(project db.Project, values map[string]jsontext.Value) {
		_, err := s.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{ProjectID: project.ID, Actor: "operator", Patch: values})
		require.NoError(t, err)
	}
	patch(source, map[string]jsontext.Value{
		"role": jsontext.Value(`"inbox"`), "custom.limits": jsontext.Value(`{"open":3}`),
		"area": jsontext.Value(`"research"`),
	})
	_, err = s.SetCronProjectPause(ctx, db.SetCronProjectPauseIn{ProjectID: source.ID, Actor: "operator", Paused: true})
	require.NoError(t, err)
	patch(target, map[string]jsontext.Value{"area": jsontext.Value(`"platform"`), "custom.owner": jsontext.Value(`"user-a"`)})
	before, err := s.ProjectByID(ctx, target.ID)
	require.NoError(t, err)

	merge := func(name string) (db.ProjectMergeResult, error) {
		return s.MergeProjects(ctx, db.MergeProjectsParams{
			SourceProjectID: source.ID, TargetProjectID: target.ID, TargetName: &name, Actor: "operator",
		})
	}
	_, err = merge(taken.Name)
	require.ErrorIs(t, err, db.ErrProjectNameExists)
	_, err = s.ProjectByID(ctx, source.ID)
	require.NoError(t, err, "a refused merge keeps the source")
	refused, err := s.ProjectByID(ctx, target.ID)
	require.NoError(t, err)
	require.Equal(t, before, refused, "a refused merge leaves the target as it was")

	merged, err := merge(source.Name)
	require.NoError(t, err, "the target can take the name of the project it absorbs")
	after, err := s.ProjectByID(ctx, target.ID)
	require.NoError(t, err)
	require.Equal(t, "metadata-source", after.Name)
	require.JSONEq(t, `{"area":"platform","custom.owner":"user-a","custom.limits":{"open":3},"role":"inbox"}`, string(after.Metadata))
	require.Equal(t, before.Revision+1, after.Revision)
	require.NotNil(t, merged.MetadataEvent, "event readers learn about the copied keys")
	require.Equal(t, "project.metadata_updated", merged.MetadataEvent.Type)
	require.Equal(t, "operator", merged.MetadataEvent.Actor)
	require.JSONEq(t, `{"diff":{"custom.limits":{"from":null,"to":{"open":3}}},"revision_new":3}`, merged.MetadataEvent.Payload)
	require.NotNil(t, merged.InboxEvent, "event readers learn about the local Inbox transfer")
	require.Equal(t, db.ProjectInboxUpdatedEventType, merged.InboxEvent.Type)
	require.JSONEq(t, `{"diff":{"role":{"from":null,"to":"inbox"}},"revision_new":3}`, merged.InboxEvent.Payload)
	_, dropped, err := db.MergeProjectMetadata(merged.Source.Metadata, merged.Target.Metadata)
	require.NoError(t, err)
	require.Len(t, dropped, 2, "the result names what the target did not take over")
	require.JSONEq(t, `"research"`, string(dropped["area"]))
	require.Contains(t, dropped, "cron.pause")
	return nil
}
