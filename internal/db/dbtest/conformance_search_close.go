package dbtest

import (
	"context"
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
	require.Len(t, hits, 1)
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
	require.Len(t, hits, 1)
	require.Equal(t, []int64{history.ID}, searchCandidateIDs(hits))
	require.Contains(t, hits[0].MatchedIn, "close_message")
	hits, err = store.SearchFTS(db.WithAuthorizedProjects(ctx, []string{target.UID}), params)
	require.NoError(t, err)
	require.Empty(t, hits)
	_, _, _, err = store.ReopenIssue(ctx, history.ID, "tester")
	require.NoError(t, err)
	closeIssue(history, "Confirmed cafe quasar in the target")
	hits, err = store.SearchFTS(ctx, params)
	require.NoError(t, err)
	require.Equal(t, []int64{history.ID}, searchCandidateIDs(hits))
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
		i, err := CreateFixtureIssue(ctx, store, project.ID, title, "tester", nil)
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
	require.Len(t, hits, 3)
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

// Close messages match path parts and words inside unspaced text, as titles,
// bodies, and comments do, with the same access and ranking rules.
func checkCloseMessageWords(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	create := func(title, body string) db.Issue {
		t.Helper()
		i, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Body: body, Author: "tester"})
		require.NoError(t, err)
		return i
	}
	inBody := create("body", "修复登录页面")
	inComment := create("comment", "")
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: inComment.ID, Author: "tester", Body: "修复登录页面"})
	require.NoError(t, err)
	closed := create("closed", "")
	_, _, _, err = store.CloseIssue(ctx, closed.ID, "done", "tester", "bluebird suffix 修复登录页面崩溃 in auth/session.go", nil)
	require.NoError(t, err)
	search := func(ctx context.Context, projectID int64, query string) []db.SearchCandidate {
		t.Helper()
		hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: projectID, Query: query})
		require.NoError(t, err, query)
		return hits
	}
	require.Empty(t, search(ctx, project.ID, "blue"))
	for _, query := range []string{"bluebird suffix", "session.go", "崩溃", "closed 崩溃 session.go"} {
		hits := search(ctx, project.ID, query)
		require.Equal(t, []int64{closed.ID}, searchCandidateIDs(hits), query)
		require.NotEmpty(t, hits, query)
		require.Contains(t, hits[0].MatchedIn, "close_message", query)
		require.Zero(t, hits[0].Score, query)
		require.Empty(t, search(db.WithAuthorizedProjects(ctx, []string{}), project.ID, query), query)
		require.Len(t, search(db.WithAuthorizedProjects(ctx, []string{project.UID}), project.ID, query), 1, query)
	}
	// The closed issue matches only in its close message, so it ranks last,
	// whichever way a backend breaks ties.
	last := create("last", "修复登录页面")
	hits := search(ctx, project.ID, "登录")
	require.Len(t, hits, 4)
	require.ElementsMatch(t, []int64{inBody.ID, inComment.ID, last.ID}, searchCandidateIDs(hits[:3]))
	require.Positive(t, hits[2].Score)
	require.Equal(t, closed.ID, hits[3].Issue.ID)
	require.Zero(t, hits[3].Score)

	target, err := store.CreateProject(ctx, "target-project")
	require.NoError(t, err)
	current, err := store.IssueByID(ctx, closed.ID)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: closed.ID, FromProjectID: project.ID, ToProjectID: target.ID,
		IfMatchRev: current.Revision, Actor: "tester",
	})
	require.NoError(t, err)
	for _, query := range []string{"session.go", "崩溃"} {
		require.Empty(t, search(ctx, project.ID, query), query)
		require.Equal(t, []int64{closed.ID}, searchCandidateIDs(search(ctx, target.ID, query)), query)
		require.Empty(t, search(db.WithAuthorizedProjects(ctx, []string{target.UID}), target.ID, query), query)
	}
	return nil
}
