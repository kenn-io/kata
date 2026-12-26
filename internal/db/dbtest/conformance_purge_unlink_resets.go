package dbtest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// A purge takes links away from issues in other projects. Local clients of
// those projects must reload, but federated spokes must not: their history is
// intact, and a re-bootstrap can cost them local work.
func checkPurgeResetsUnlinkedProjects(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	newProject := func(name string) db.Project {
		project, err := store.CreateProject(ctx, name)
		require.NoError(t, err)
		return project
	}
	newIssue := func(project db.Project, title string, links ...db.InitialLink) db.Issue {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "worker", Links: links})
		require.NoError(t, err)
		return issue
	}
	for _, scope := range []string{"issue", "project"} {
		t.Run(scope, func(t *testing.T) {
			purged := newProject("unlink-purged-" + scope)
			outgoing := newProject("unlink-outgoing-" + scope)
			incoming := newProject("unlink-incoming-" + scope)
			unrelated := newProject("unlink-unrelated-" + scope)

			dependent := newIssue(incoming, "Blocked by the purged issue")
			gone := newIssue(purged, "Purged issue", db.InitialLink{Type: "blocks", ToNumber: dependent.ID})
			newIssue(outgoing, "Child of the purged issue", db.InitialLink{Type: "parent", ToNumber: gone.ID})
			for _, project := range []db.Project{outgoing, incoming} {
				_, err := store.EnableProjectFederation(ctx, project.ID, "worker")
				require.NoError(t, err)
			}
			before, err := store.MaxEventID(ctx)
			require.NoError(t, err)

			var cursor *int64
			var published []int64
			if scope == "issue" {
				log, err := store.PurgeIssue(ctx, gone.ID, "worker", nil)
				require.NoError(t, err)
				cursor, published = log.PurgeResetAfterEventID, log.ResetProjectIDs
			} else {
				_, _, err := store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: purged.ID, Actor: "worker", Force: true})
				require.NoError(t, err)
				log, err := store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: purged.ID, Actor: "worker"})
				require.NoError(t, err)
				cursor, published = log.PurgeResetAfterEventID, log.ResetProjectIDs
			}
			require.NotNil(t, cursor)
			require.ElementsMatch(t, []int64{purged.ID, outgoing.ID, incoming.ID}, published)

			for _, project := range []db.Project{outgoing, incoming} {
				reset, err := store.PurgeResetCheck(ctx, before, project.ID)
				require.NoError(t, err)
				require.Equal(t, *cursor, reset, project.Name)
				reset, err = store.PurgeResetCheck(ctx, *cursor, project.ID)
				require.NoError(t, err)
				require.Zero(t, reset, "a client past the reset need not repeat it")

				page, err := store.ReadFederation(ctx, db.FederationReadParams{
					ProjectID: project.ID, AfterID: before, Limit: 100, Features: db.SupportedEventFeatures,
				})
				require.NoError(t, err)
				require.Zero(t, page.ResetAfterID, "a lost link must not reset spokes of %s", project.Name)
			}
			reset, err := store.PurgeResetCheck(ctx, before, unrelated.ID)
			require.NoError(t, err)
			require.Zero(t, reset, "a project without a lost link is not invalidated")
		})
	}
	return nil
}
