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

// A blocker that departed by deletion or archive still decides who sees the
// unblock request by project access alone: a caller who may read the blocker's
// project sees it, and one who may not does not.
func TestUnblockProjectionDecidesDepartedBlockersByProjectAccess(t *testing.T) {
	for _, departure := range []string{"closed", "deleted", "archived"} {
		t.Run(departure, func(t *testing.T) {
			ctx := t.Context()
			store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			own, err := store.CreateProject(ctx, "example-project")
			require.NoError(t, err)
			other, err := store.CreateProject(ctx, "other-project")
			require.NoError(t, err)
			blocker := createScopedAuthIssue(t, store, other.ID, "Prerequisite", nil)
			switch departure {
			case "closed":
				_, _, _, err = store.CloseIssue(ctx, blocker.ID, "done", "coordinator", "", nil)
			case "deleted":
				_, _, _, err = store.SoftDeleteIssue(ctx, blocker.ID, "coordinator", "")
			case "archived":
				_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: other.ID, Actor: "coordinator", Force: true})
			}
			require.NoError(t, err)
			slot, err := notification.MarshalSystem(notification.Unblocked, blocker.UID)
			require.NoError(t, err)
			raw := fmt.Appendf(nil, `{"metadata":{%q:%s}}`, notification.MetadataKey("worker"), slot)

			both := db.WithAuthorizedProjects(ctx, []string{own.UID, other.UID})
			projected, err := projectNotificationJSON(both, store, raw)
			require.NoError(t, err)
			require.Contains(t, string(projected), "No open blockers remain.", "a caller who may read the blocker's project")

			ownOnly := db.WithAuthorizedProjects(ctx, []string{own.UID})
			projected, err = projectNotificationJSON(ownOnly, store, raw)
			require.NoError(t, err)
			require.NotContains(t, string(projected), "No open blockers remain.", "a caller who may not")
		})
	}
}
