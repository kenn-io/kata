package daemon

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

type lookalikeQueryRecordingStore struct {
	lookalikeCandidateStore
	query      string
	titleQuery string
	titleBody  string
	titleOnly  bool
}

func (s *lookalikeQueryRecordingStore) SearchFTSAny(_ context.Context, params db.SearchFTSParams) ([]db.SearchCandidate, error) {
	s.query = params.Query
	s.titleQuery = params.TitleQuery
	s.titleBody = params.TitleBody
	s.titleOnly = params.TitleOnly
	return s.candidates, nil
}

func TestMatchLookalikesBoundsSearchQuery(t *testing.T) {
	store := &lookalikeQueryRecordingStore{}
	in := &api.CreateIssueRequest{ProjectID: 7}
	in.Body.Title = "full issue title"
	in.Body.Body = strings.Repeat("界", 499) + "留 discard-this-suffix"

	_, err := matchLookalikes(t.Context(), ServerConfig{DB: store}, in)

	require.NoError(t, err)
	assert.Contains(t, store.query, in.Body.Title)
	assert.Equal(t, in.Body.Body, store.titleBody)
	assert.Equal(t, in.Body.Title, store.titleQuery)
	assert.Contains(t, store.query, "留")
	assert.NotContains(t, store.query, "discard-this-suffix")
	assert.True(t, utf8.ValidString(store.query))

	store = &lookalikeQueryRecordingStore{}
	in.Body.Title = strings.Repeat("界", 499) + "留 discarded-title-suffix"
	in.Body.Body = "plain body"

	_, err = matchLookalikes(t.Context(), ServerConfig{DB: store}, in)

	require.NoError(t, err)
	assert.Contains(t, store.query, "plain body")
	assert.Equal(t, "plain body", store.titleBody)
	assert.Contains(t, store.query, "留")
	assert.NotContains(t, store.query, "discarded-title-suffix")
	assert.Equal(t, strings.Repeat("界", 499)+"留", store.titleQuery)
	assert.True(t, utf8.ValidString(store.query))
}

func TestMatchLookalikesIgnoreBody(t *testing.T) {
	candidate := db.SearchCandidate{Issue: db.Issue{UID: "near-title", Title: "fix login crash now", Body: "Safari double-submits the callback"}}
	for _, body := range []string{"Part of the login plan. Todo task.", "Safari double-submits the callback"} {
		store := &lookalikeQueryRecordingStore{}
		store.candidates = []db.SearchCandidate{candidate}
		in := &api.CreateIssueRequest{ProjectID: 7}
		in.Body.Title = "fix login crash"
		in.Body.Body = body
		in.Body.LookalikeBody = "ignore"

		matches, err := matchLookalikes(t.Context(), ServerConfig{DB: store}, in)

		require.NoError(t, err)
		assert.Equal(t, "fix login crash", store.query)
		assert.Empty(t, store.titleBody)
		assert.True(t, store.titleOnly)
		require.Len(t, matches, 1)
		assert.InDelta(t, 0.75, matches[0].score, 1e-9)
		assert.False(t, matches[0].exactTitle)
	}
}

type lookalikeCandidateStore struct {
	db.Storage
	candidates []db.SearchCandidate
	listIssues func(db.ListIssuesParams) ([]db.Issue, error)
}

func (s *lookalikeCandidateStore) ListIssues(_ context.Context, params db.ListIssuesParams) ([]db.Issue, error) {
	if s.listIssues != nil {
		return s.listIssues(params)
	}
	return nil, nil
}

func (s *lookalikeCandidateStore) SearchFTSAny(_ context.Context, _ db.SearchFTSParams) ([]db.SearchCandidate, error) {
	return s.candidates, nil
}

func TestMatchLookalikesExactTitleGate(t *testing.T) {
	for _, tc := range []struct {
		name, title      string
		hits, qualifying int
		lookup           bool
		wantCandidates   int
	}{
		{"full page", "Inventory page crashes", 20, 19, true, 20},
		{"underfull page", "Inventory page crashes", 19, 0, false, 0},
		{"scorer stop word remains searchable", "the", 0, 0, false, 0},
		{"Unicode", "𞤢", 0, 0, true, 20},
		{"PostgreSQL tag", "<T>", 0, 0, true, 20},
		{"title past search prefix", strings.Repeat("x", 501), 0, 0, true, 0},
		{"twenty qualifying FTS hits", "Inventory page crashes", 20, 20, false, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := &api.CreateIssueRequest{ProjectID: 7}
			in.Body.Title = tc.title
			in.Body.Body = "apples bananas cherries dates elderberries figs grapes hazelnuts"
			in.Body.LookalikeExcludeLabels = []string{"kata-plan"}
			scope := &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: "01HAAAAAAAAAAAAAAAAAAAAAAA", RootIssueUID: "01HBBBBBBBBBBBBBBBBBBBBBBB"}
			ctx := WithPrincipal(t.Context(), Principal{Kind: PrincipalDBToken, Scope: scope})
			store := &lookalikeCandidateStore{}
			for i := range tc.hits {
				title, body := "Inventory page loads", "apples"
				if i < tc.qualifying {
					title, body = tc.title, in.Body.Body
					if i == 0 {
						body = ""
					}
				}
				store.candidates = append(store.candidates, db.SearchCandidate{Issue: db.Issue{UID: fmt.Sprintf("fts-%d", i), Title: title, Body: body}})
			}
			calls := 0
			store.listIssues = func(params db.ListIssuesParams) ([]db.Issue, error) {
				calls++
				require.True(t, tc.lookup, "unexpected exact-title lookup")
				require.Equal(t, tc.title, params.ExactTitle)
				require.Equal(t, int64(7), params.ProjectID)
				require.Equal(t, scope, params.IssueScope)
				require.Equal(t, 20, params.Limit)
				require.True(t, params.ShortestBodyFirst)
				require.Equal(t, []string{"kata-plan"}, params.ExcludeLabels)
				rows := make([]db.Issue, 20)
				for i := range rows {
					rows[i] = db.Issue{UID: fmt.Sprintf("exact-%d", i), Title: tc.title}
				}
				if len(store.candidates) > 0 {
					rows[0] = store.candidates[0].Issue
				}
				return rows, nil
			}
			matches, err := matchLookalikes(ctx, ServerConfig{DB: store}, in)
			require.NoError(t, err)
			if tc.lookup {
				assert.Equal(t, 1, calls)
			} else {
				assert.Zero(t, calls)
			}
			assert.Len(t, matches, tc.wantCandidates)
			seen := map[string]bool{}
			for _, match := range matches {
				assert.False(t, seen[match.issue.UID], "duplicate candidate %v", match.issue.UID)
				seen[match.issue.UID] = true
			}
		})
	}
}

func TestMatchLookalikesSortsByScoreThenUpdated(t *testing.T) {
	in := &api.CreateIssueRequest{ProjectID: 7}
	in.Body.Title = "Inventory page crashes"
	in.Body.Body = "apples bananas cherries dates"
	older := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	store := &lookalikeCandidateStore{candidates: []db.SearchCandidate{
		{Issue: db.Issue{UID: "same-title-older", Title: in.Body.Title, Body: "unrelated words entirely", UpdatedAt: older}},
		{Issue: db.Issue{UID: "same-title-newer", Title: in.Body.Title, Body: "other text altogether", UpdatedAt: older.Add(time.Hour)}},
		{Issue: db.Issue{UID: "same-text", Title: in.Body.Title, Body: in.Body.Body, UpdatedAt: older.Add(-time.Hour)}},
	}}

	matches, err := matchLookalikes(t.Context(), ServerConfig{DB: store}, in)

	require.NoError(t, err)
	uids := make([]string, len(matches))
	for i, m := range matches {
		uids[i] = m.issue.UID
	}
	assert.Equal(t, []string{"same-text", "same-title-newer", "same-title-older"}, uids)
}

func closedLookalike(title, body, uid string) db.SearchCandidate {
	done := "done"
	return db.SearchCandidate{
		Issue: db.Issue{
			UID:          uid,
			ShortID:      uid[:4],
			Title:        title,
			Body:         body,
			Status:       "closed",
			ClosedReason: &done,
		},
	}
}

func TestMatchLookalikesConflictMessageCountsClosedCandidates(t *testing.T) {
	title := "printer jams on tray two"
	body := "paper path sensor reports a jam after pickup"
	in := &api.CreateIssueRequest{ProjectID: 3}
	in.Body.Title = title
	in.Body.Body = body

	t.Run("single closed candidate", func(t *testing.T) {
		store := &lookalikeCandidateStore{candidates: []db.SearchCandidate{
			closedLookalike(title, body, "01J5EXAMPLE000000000000EXA"),
		}}

		matches, err := matchLookalikes(t.Context(), ServerConfig{DB: store}, in)
		require.NoError(t, err)
		apiErr := duplicateCandidatesError(make([]api.LookalikeCandidate, len(matches)))

		assert.Equal(t, 409, apiErr.Status)
		assert.Equal(t, "duplicate_candidates", apiErr.Code)
		assert.Equal(t, "1 existing issue matches this title", apiErr.Message)
		assert.NotContains(t, apiErr.Message, "open")
	})

	t.Run("multiple closed candidates", func(t *testing.T) {
		store := &lookalikeCandidateStore{candidates: []db.SearchCandidate{
			closedLookalike(title, body, "01J5EXAMPLE000000000000EXA"),
			closedLookalike(title, body, "01J5EXAMPLE000000000000EXB"),
		}}

		matches, err := matchLookalikes(t.Context(), ServerConfig{DB: store}, in)
		require.NoError(t, err)
		apiErr := duplicateCandidatesError(make([]api.LookalikeCandidate, len(matches)))

		assert.Equal(t, 409, apiErr.Status)
		assert.Equal(t, "2 existing issues match this title", apiErr.Message)
		assert.NotContains(t, apiErr.Message, "open")
	})
}

type lookalikeReadCountingStore struct {
	db.Storage
	labels, claims, closeMessages int
}

func (s *lookalikeReadCountingStore) LabelsByIssues(ctx context.Context, projectID int64, issueIDs []int64) (map[int64][]string, error) {
	s.labels++
	return s.Storage.LabelsByIssues(ctx, projectID, issueIDs)
}

func (s *lookalikeReadCountingStore) LiveClaimsByIssues(ctx context.Context, projectID int64, issueIDs []int64) (map[int64]db.IssueClaim, error) {
	s.claims++
	return s.Storage.LiveClaimsByIssues(ctx, projectID, issueIDs)
}

func (s *lookalikeReadCountingStore) LatestCloseMessages(ctx context.Context, projectID int64, issueUIDs []string) (map[string]string, error) {
	s.closeMessages++
	return s.Storage.LatestCloseMessages(ctx, projectID, issueUIDs)
}

// Enriching candidates costs the same store reads for one match as for twenty.
func TestLookalikeCandidatesBatchesReads(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	closedMatches := func(projectName string, federated bool) (db.Project, []lookalikeMatch) {
		project, err := store.CreateProject(ctx, projectName)
		require.NoError(t, err)
		if federated {
			_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
			require.NoError(t, err)
		}
		matches := make([]lookalikeMatch, 20)
		for i := range matches {
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("closed work %d", i), Author: "tester"})
			require.NoError(t, err)
			closed, _, _, err := store.CloseIssue(ctx, issue.ID, "done", "tester", "finished", nil)
			require.NoError(t, err)
			matches[i] = lookalikeMatch{issue: closed, score: 1}
		}
		return project, matches
	}
	hub, hubMatches := closedMatches("hub-project", true)
	for _, n := range []int{1, 20} {
		counting := &lookalikeReadCountingStore{Storage: store}

		candidates, err := lookalikeCandidates(ctx, ServerConfig{DB: counting}, hub.ID, hub.Name, hubMatches[:n])

		require.NoError(t, err)
		require.Len(t, candidates, n)
		assert.Equal(t, "finished", candidates[n-1].CloseMessage)
		assert.Equal(t, lookalikeReadCountingStore{Storage: store, labels: 1, claims: 1, closeMessages: 1}, *counting, "%d candidates", n)
	}

	local, localMatches := closedMatches("example-project", false)
	counting := &lookalikeReadCountingStore{Storage: store}
	_, err := lookalikeCandidates(ctx, ServerConfig{DB: counting}, local.ID, local.Name, localMatches)
	require.NoError(t, err)
	assert.Zero(t, counting.claims, "a project without leases needs no lease read")
}
