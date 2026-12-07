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
