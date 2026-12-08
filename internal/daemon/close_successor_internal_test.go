package daemon

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestCloseSuccessorHiddenFromCallersWithoutTheTargetProject(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	home, err := store.CreateProject(t.Context(), "home-project")
	require.NoError(t, err)
	other, err := store.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	old, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: home.ID, Title: "old plan", Author: "tester"})
	require.NoError(t, err)
	replacement, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: other.ID, Title: "new plan", Author: "tester"})
	require.NoError(t, err)
	closed, _, _, err := store.CloseIssueWithEvents(t.Context(), old.ID, "superseded", "tester",
		"Replaced by the plan in the other project.", []db.Evidence{{Type: "superseded-by", IssueRef: replacement.UID}})
	require.NoError(t, err)

	all, err := closeSuccessor(t.Context(), store, &projectNames{store: store, byID: map[int64]string{}}, closed)
	require.NoError(t, err)
	require.NotNil(t, all)
	require.Equal(t, "other-project#"+replacement.ShortID, all.QualifiedID)

	homeOnly := db.WithAuthorizedProjects(t.Context(), []string{home.UID})
	hidden, err := closeSuccessor(homeOnly, store, &projectNames{store: store, byID: map[int64]string{}}, closed)
	require.NoError(t, err)
	require.Nil(t, hidden, "a caller restricted to the closed issue's project must not learn the other project's issue")
}

// A successor in an archived project is hidden: opening it reports the project
// as not found. Both UID evidence and refs stored as typed are covered.
func TestCloseSuccessorHiddenInArchivedProject(t *testing.T) {
	for _, typed := range []bool{false, true} {
		t.Run(map[bool]string{false: "uid", true: "typed"}[typed], func(t *testing.T) {
			store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			home, err := store.CreateProject(t.Context(), "home-project")
			require.NoError(t, err)
			other, err := store.CreateProject(t.Context(), "other-project")
			require.NoError(t, err)
			old, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: home.ID, Title: "old plan", Author: "tester"})
			require.NoError(t, err)
			replacement, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: other.ID, Title: "new plan", Author: "tester"})
			require.NoError(t, err)
			ref := replacement.UID
			if typed {
				ref = "other-project#" + replacement.ShortID
			}
			closed, _, _, err := store.CloseIssueWithEvents(t.Context(), old.ID, "superseded", "tester",
				"Replaced.", []db.Evidence{{Type: "superseded-by", IssueRef: ref}})
			require.NoError(t, err)
			names := func() *projectNames { return &projectNames{store: store, byID: map[int64]string{}} }

			got, err := closeSuccessor(t.Context(), store, names(), closed)
			require.NoError(t, err)
			require.NotNil(t, got, "visible while the project is active")

			_, _, err = store.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: other.ID, Actor: "admin", Force: true})
			require.NoError(t, err)
			got, err = closeSuccessor(t.Context(), store, names(), closed)
			require.NoError(t, err)
			require.Nil(t, got)

			// A project name already cached by relationship hydration must not
			// skip the archive check.
			cached := &projectNames{store: store, byID: map[int64]string{other.ID: other.Name, home.ID: home.Name}}
			got, err = closeSuccessor(t.Context(), store, cached, closed)
			require.NoError(t, err)
			require.Nil(t, got, "cached project name bypassed the archive check")
		})
	}
}
