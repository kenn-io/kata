package daemon

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/notification"
)

// unblockProjectionFixture returns a store holding two projects.
func unblockProjectionFixture(t *testing.T) (*sqlitestore.Store, db.Project, db.Project) {
	t.Helper()
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	own, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	other, err := store.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	return store, own, other
}

// unblockSlots is issue metadata holding an unblock request with blockers.
func unblockSlots(t *testing.T, blockers string) []byte {
	t.Helper()
	slot, err := notification.MarshalSystem(notification.Unblocked, blockers)
	require.NoError(t, err)
	return fmt.Appendf(nil, `{%q:%s}`, notification.MetadataKey("worker"), slot)
}

// A deleted blocker still departed: a caller who may read its project sees
// the request, and one who may not does not.
func TestUnblockProjectionDecidesDeletedBlockersByProjectAccess(t *testing.T) {
	for _, departure := range []string{"closed", "deleted"} {
		t.Run(departure, func(t *testing.T) {
			ctx := t.Context()
			store, own, other := unblockProjectionFixture(t)
			blocker := createScopedAuthIssue(t, store, own.ID, "Prerequisite", nil)
			var err error
			if departure == "deleted" {
				_, _, _, err = store.SoftDeleteIssue(ctx, blocker.ID, "coordinator", "")
			} else {
				_, _, _, err = store.CloseIssue(ctx, blocker.ID, "done", "coordinator", "", nil)
			}
			require.NoError(t, err)
			raw := fmt.Appendf(nil, `{"metadata":%s}`, unblockSlots(t, blocker.UID))

			projected, err := projectNotificationJSON(db.WithAuthorizedProjects(ctx, []string{own.UID}), store, raw)
			require.NoError(t, err)
			require.Contains(t, string(projected), "No open blockers remain.", "a caller who may read the blocker's project")

			projected, err = projectNotificationJSON(db.WithAuthorizedProjects(ctx, []string{other.UID}), store, raw)
			require.NoError(t, err)
			require.NotContains(t, string(projected), "No open blockers remain.", "a caller who may not")
		})
	}
}

// A request marked for a blocker in another project names no issue a read can
// check, so every restricted caller misses it, wherever the slot appears: in
// metadata, in a metadata event, or in a move event's snapshot.
func TestUnblockProjectionHidesOtherProjectBlockersEverywhere(t *testing.T) {
	ctx := t.Context()
	store, own, other := unblockProjectionFixture(t)
	slots := unblockSlots(t, notification.OtherProjectBlocker)
	both := db.WithAuthorizedProjects(ctx, []string{own.UID, other.UID})
	for name, raw := range map[string][]byte{
		"metadata":      fmt.Appendf(nil, `{"metadata":%s}`, slots),
		"created event": fmt.Appendf(nil, `{"type":"issue.created","payload":{"metadata":%s}}`, slots),
		"move event":    fmt.Appendf(nil, `{"type":"issue.moved","payload":{"snapshot":{"metadata":%s}}}`, slots),
	} {
		t.Run(name, func(t *testing.T) {
			projected, err := projectNotificationJSON(both, store, raw)
			require.NoError(t, err)
			require.NotContains(t, string(projected), "No open blockers remain.")
			unrestricted, err := projectNotificationJSON(ctx, store, raw)
			require.NoError(t, err)
			require.Contains(t, string(unrestricted), "No open blockers remain.", "an unrestricted caller still sees it")
		})
	}
}
