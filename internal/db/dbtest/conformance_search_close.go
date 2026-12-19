package dbtest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/pagination"
)

func checkSearchCloseMessages(t *testing.T, store db.Storage, backend Backend) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "search-project")
	require.NoError(t, err)
	create := func(title string) db.Issue {
		t.Helper()
		i, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Body: "browser", Author: "tester"})
		require.NoError(t, err)
		return i
	}
	closeIssue := func(i db.Issue, message string) *db.Event {
		t.Helper()
		_, event, changed, err := store.CloseIssue(ctx, i.ID, "done", "tester", message, []db.Evidence{{Type: "test", Command: "evidenceonly"}})
		require.NoError(t, err)
		require.True(t, changed)
		require.NotNil(t, event)
		return event
	}
	history := create("login")
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: history.ID, Author: "tester", Body: "timeout"})
	require.NoError(t, err)
	_, err = store.AddLabel(ctx, history.ID, "bug", "tester")
	require.NoError(t, err)
	first := closeIssue(history, "Repaired café synchronization")
	// A relay reset can retain the issue UID without a local issue ID.
	require.NoError(t, backend.DetachEventIssueID(ctx, store, first.ID))
	params := db.SearchFTSParams{ProjectID: project.ID, Query: "cafe", Status: "closed"}
	hits, err := store.SearchFTS(ctx, params)
	require.NoError(t, err)
	require.Equal(t, []int64{history.ID}, searchCandidateIDs(hits))
	require.Equal(t, []string{"close_message"}, hits[0].MatchedIn)
	hits, err = store.SearchFTSAny(ctx, params)
	require.NoError(t, err)
	require.Empty(t, hits)

	_, _, _, err = store.ReopenIssue(ctx, history.ID, "tester")
	require.NoError(t, err)
	for _, tc := range []struct {
		status string
		want   int
	}{{"open", 1}, {"closed", 0}, {"", 1}} {
		params.Status = tc.status
		hits, err = store.SearchFTS(ctx, params)
		require.NoError(t, err)
		require.Len(t, hits, tc.want)
	}
	closeIssue(history, "Verified quasar repair")
	checkCloseMessageFields(t, store, project)

	other := create("unrelated")
	params = db.SearchFTSParams{ProjectID: project.ID, Query: "cafe quasar", Labels: []string{"BUG"}, Limit: 1}
	hits, err = store.SearchFTS(ctx, params)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	for _, exclude := range []db.SearchFTSParams{
		{Labels: []string{"other"}},
		{ExcludeLabels: []string{"BUG"}},
		{AllowedIssueIDs: []int64{other.ID}},
		{IssueScope: &db.APITokenScope{RootIssueUID: other.UID, ProjectUID: project.UID}},
		{After: &pagination.Position{CreatedAt: history.CreatedAt, ID: history.ID}},
	} {
		exclude.ProjectID, exclude.Query = project.ID, params.Query
		hits, err = store.SearchFTS(ctx, exclude)
		require.NoError(t, err)
		require.Empty(t, hits)
	}
	hits, err = store.SearchFTS(db.WithAuthorizedProjects(ctx, []string{}), params)
	require.NoError(t, err)
	require.Empty(t, hits)
	_, _, _, err = store.SoftDeleteIssue(ctx, history.ID, "tester", "")
	require.NoError(t, err)
	hits, err = store.SearchFTS(ctx, params)
	require.NoError(t, err)
	require.Empty(t, hits)
	params.IncludeDeleted = true
	hits, err = store.SearchFTS(ctx, params)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	restored, _, _, err := store.RestoreIssue(ctx, history.ID, "tester")
	require.NoError(t, err)
	target, err := store.CreateProject(ctx, "target-project")
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: history.ID, FromProjectID: project.ID, ToProjectID: target.ID,
		IfMatchRev: restored.Revision, Actor: "tester",
	})
	require.NoError(t, err)
	params.Labels, params.IncludeDeleted = nil, false
	hits, err = store.SearchFTS(ctx, params)
	require.NoError(t, err)
	require.Empty(t, hits)
	params.ProjectID = target.ID
	hits, err = store.SearchFTS(ctx, params)
	require.NoError(t, err)
	require.Equal(t, []int64{history.ID}, searchCandidateIDs(hits))
	both := db.WithAuthorizedProjects(ctx, []string{project.UID, target.UID})
	hits, err = store.SearchFTS(both, params)
	require.NoError(t, err)
	require.Equal(t, []int64{history.ID}, searchCandidateIDs(hits))
	for _, tc := range []struct {
		name     string
		projects []string
		scope    *db.APITokenScope
	}{
		{"destination only", []string{target.UID}, nil},
		{"destination subtree", nil, &db.APITokenScope{RootIssueUID: history.UID, ProjectUID: target.UID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := params
			p.IssueScope = tc.scope
			found, err := store.SearchFTS(db.WithAuthorizedProjects(ctx, tc.projects), p)
			require.NoError(t, err)
			require.Empty(t, searchCandidateIDs(found))
		})
	}
	_, err = store.PurgeIssue(ctx, history.ID, "tester", nil)
	require.NoError(t, err)
	hits, err = store.SearchFTS(ctx, params)
	require.NoError(t, err)
	require.Empty(t, hits)
	return nil
}

// A stronger close match cannot displace an existing result, even at LIMIT 1.
// Cursor pages still follow creation order across both groups.
func checkCloseMessageRanking(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "search-project")
	require.NoError(t, err)
	create := func(title string) db.Issue {
		t.Helper()
		i, err := createFixtureIssue(ctx, store, project.ID, title, "tester", nil)
		require.NoError(t, err)
		return i
	}
	history := create("earliest")
	one := create("signal")
	create("signal")
	params := db.SearchFTSParams{ProjectID: project.ID, Query: "signal"}
	before, err := store.SearchFTS(ctx, params)
	require.NoError(t, err)
	require.Len(t, before, 2)
	for _, issue := range []db.Issue{before[1].Issue, history} {
		_, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "tester", "signal signal signal", nil)
		require.NoError(t, err)
	}
	hits, err := store.SearchFTS(ctx, params)
	require.NoError(t, err)
	require.Equal(t, append(searchCandidateIDs(before), history.ID), searchCandidateIDs(hits))
	require.Positive(t, hits[1].Score)
	require.Equal(t, before[1].Score, hits[1].Score)
	require.Zero(t, hits[2].Score)
	require.Equal(t, []string{"title", "close_message"}, hits[1].MatchedIn)
	checkRankedClosePage(t, store, params, before[0].Issue.ID, history, one)
	return nil
}

func checkRankedClosePage(t *testing.T, store db.Storage, params db.SearchFTSParams, first int64, history, one db.Issue) {
	t.Helper()
	ctx := t.Context()
	params.Limit = 1
	hits, err := store.SearchFTS(ctx, params)
	require.NoError(t, err)
	require.Equal(t, []int64{first}, searchCandidateIDs(hits))
	params.StableOrder = true
	hits, err = store.SearchFTS(ctx, params)
	require.NoError(t, err)
	require.Equal(t, []int64{history.ID}, searchCandidateIDs(hits))
	params.After = &pagination.Position{CreatedAt: history.CreatedAt, ID: history.ID}
	hits, err = store.SearchFTS(ctx, params)
	require.NoError(t, err)
	require.Equal(t, []int64{one.ID}, searchCandidateIDs(hits))
}

func checkCloseMessageFields(t *testing.T, store db.Storage, project db.Project) {
	t.Helper()
	for _, tc := range []struct {
		query  string
		fields []string
	}{
		{"login browser timeout cafe quasar", []string{"title", "body", "comments", "close_message"}},
		{"cafe quasar", []string{"close_message"}},
		{"evidenceonly", nil},
	} {
		hits, err := store.SearchFTS(t.Context(), db.SearchFTSParams{ProjectID: project.ID, Query: tc.query})
		require.NoError(t, err)
		if tc.fields == nil {
			require.Empty(t, hits)
			continue
		}
		require.Len(t, hits, 1)
		require.Equal(t, tc.fields, hits[0].MatchedIn)
		require.Zero(t, hits[0].Score, tc.query)
	}
}
