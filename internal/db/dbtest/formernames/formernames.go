// Package formernames checks that stores find where a released project name went.
package formernames

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// Check covers names released by a rename, by a merge's source, and by a merge
// that renames its target.
func Check(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	shop, err := store.CreateProject(ctx, "former-shop")
	require.NoError(t, err)
	_, _, _, err = store.RenameProjectAndEvent(ctx, shop.ID, "former-store", "user-a")
	require.NoError(t, err)
	docs, err := store.CreateProject(ctx, "former-docs")
	require.NoError(t, err)
	_, _, _, err = store.RenameProjectAndEvent(ctx, docs.ID, "former-pages", "user-a")
	require.NoError(t, err)
	_, _, err = store.ProjectByFormerName(ctx, "never-used")
	require.ErrorIs(t, err, db.ErrNotFound)

	// Names released before the merge follow the source's events to the target.
	_, err = store.MergeProjects(ctx, db.MergeProjectsParams{
		SourceProjectID: docs.ID, TargetProjectID: shop.ID,
		TargetName: new("former-depot"), Actor: "user-a",
	})
	require.NoError(t, err)
	for name, merged := range map[string]bool{
		"former-shop": false, "former-docs": false, "former-pages": true, "former-store": false,
	} {
		current, wasMerged, err := store.ProjectByFormerName(ctx, name)
		require.NoError(t, err, name)
		assert.Equal(t, "former-depot", current.Name, name)
		assert.Equal(t, merged, wasMerged, name)
	}

	// Joining a hub keeps the released names without sending them to it.
	adopted, err := store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
		ProjectID: shop.ID, HubURL: "https://hub.example", HubProjectID: 1,
		HubProjectUID: "01HZZZZZZZZZZZZZZZZZZZZZ01", HubEventFeatures: db.SupportedEventFeatures, Actor: "user-a",
	})
	require.NoError(t, err)
	for _, name := range []string{"former-shop", "former-docs"} {
		current, _, err := store.ProjectByFormerName(ctx, name)
		require.NoError(t, err, name)
		assert.Equal(t, "former-depot", current.Name, name)
	}
	pending, err := store.PendingFederationPushEvents(ctx, shop.ID, store.InstanceUID(), 0, 100)
	require.NoError(t, err)
	for _, event := range pending {
		assert.NotContains(t, []string{"project.renamed", "project.merged"}, event.Type)
	}
	assert.NotEqual(t, shop.UID, adopted.Project.UID)

	// A resync replaces pulled history but keeps the released names.
	require.NoError(t, store.ResetFederatedProject(ctx, shop.ID, 0, 0))
	for _, name := range []string{"former-shop", "former-docs"} {
		current, _, err := store.ProjectByFormerName(ctx, name)
		require.NoError(t, err, name)
		assert.Equal(t, "former-depot", current.Name, name)
	}
	return nil
}
