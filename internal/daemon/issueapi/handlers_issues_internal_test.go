package issueapi

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testfix"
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

func TestMatchLookalikesSkipsSearchWhenHostDeniesRead(t *testing.T) {
	ctx := context.WithValue(t.Context(), httpd.HostAccessStateContextKey{},
		&httpd.HostAccessState{Controller: deniedProjectHost{deniedID: 7}, Authorized: true})
	store := &lookalikeQueryRecordingStore{}
	in := &api.CreateIssueRequest{ProjectID: 7}
	in.Body.Title = "Fix login race"
	matches, err := matchLookalikes(ctx, httpd.Config{DB: store}, in)
	require.NoError(t, err)
	assert.Empty(t, matches)
	assert.Empty(t, store.query)
}

func TestMatchLookalikesBoundsSearchQuery(t *testing.T) {
	store := &lookalikeQueryRecordingStore{}
	in := &api.CreateIssueRequest{ProjectID: 7}
	in.Body.Title = "full issue title"
	in.Body.Body = strings.Repeat("界", 499) + "留 discard-this-suffix"

	_, err := matchLookalikes(t.Context(), httpd.Config{DB: store}, in)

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

	_, err = matchLookalikes(t.Context(), httpd.Config{DB: store}, in)

	require.NoError(t, err)
	assert.Contains(t, store.query, "plain body")
	assert.Equal(t, "plain body", store.titleBody)
	assert.Contains(t, store.query, "留")
	assert.NotContains(t, store.query, "discarded-title-suffix")
	assert.Equal(t, strings.Repeat("界", 499)+"留", store.titleQuery)
	assert.True(t, utf8.ValidString(store.query))
}

// With lookalike_body=ignore the body takes no part in retrieval, in either
// store call's parameters.
func TestMatchLookalikesIgnoreBodyLeavesBodyOutOfRetrieval(t *testing.T) {
	store := &lookalikeQueryRecordingStore{}
	in := &api.CreateIssueRequest{ProjectID: 7}
	in.Body.Title = "fix login crash"
	in.Body.Body = "Part of the login plan. Todo task."
	in.Body.LookalikeBody = "ignore"

	_, err := matchLookalikes(t.Context(), httpd.Config{DB: store}, in)

	require.NoError(t, err)
	assert.Equal(t, "fix login crash", store.query)
	assert.Empty(t, store.titleBody)
	assert.True(t, store.titleOnly)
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
			ctx := httpd.WithPrincipal(t.Context(), httpd.Principal{Kind: httpd.PrincipalDBToken, Scope: scope})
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
			matches, err := matchLookalikes(ctx, httpd.Config{DB: store}, in)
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

	matches, err := matchLookalikes(t.Context(), httpd.Config{DB: store}, in)

	require.NoError(t, err)
	uids := make([]string, len(matches))
	for i, m := range matches {
		uids[i] = m.issue.UID
	}
	assert.Equal(t, []string{"same-text", "same-title-newer", "same-title-older"}, uids)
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

func (s *lookalikeReadCountingStore) EffectiveCloseMessages(ctx context.Context, projectID int64, issueUIDs []string) (map[string]string, error) {
	s.closeMessages++
	return s.Storage.EffectiveCloseMessages(ctx, projectID, issueUIDs)
}

// Enriching candidates costs the same store reads for one match as for twenty.
func TestLookalikeCandidatesBatchesReads(t *testing.T) {
	ctx := t.Context()
	store := testfix.OpenStore(t)
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	matches := make([]lookalikeMatch, 20)
	for i := range matches {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("closed work %d", i), Author: "tester"})
		require.NoError(t, err)
		closed, _, _, err := store.CloseIssue(ctx, issue.ID, "done", "tester", "finished", nil)
		require.NoError(t, err)
		matches[i] = lookalikeMatch{issue: closed, score: 1}
	}
	local := &lookalikeReadCountingStore{Storage: store}
	_, err = lookalikeCandidates(ctx, httpd.Config{DB: local}, project.ID, project.Name, matches)
	require.NoError(t, err)
	assert.Zero(t, local.claims, "a project without leases needs no lease read")

	_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)
	for _, n := range []int{1, 20} {
		counting := &lookalikeReadCountingStore{Storage: store}

		candidates, err := lookalikeCandidates(ctx, httpd.Config{DB: counting}, project.ID, project.Name, matches[:n])

		require.NoError(t, err)
		require.Len(t, candidates, n)
		assert.Equal(t, "finished", candidates[n-1].CloseMessage)
		assert.Equal(t, lookalikeReadCountingStore{Storage: store, labels: 1, claims: 1, closeMessages: 1}, *counting, "%d candidates", n)
	}
}

// A caller whose reads are narrower than the project gets less of a candidate:
// no close message with restricted projects, and nothing beyond the reference
// when an embedded host decides access, since the host may deny it issue reads.
func TestLookalikeCandidatesFollowCallerAccess(t *testing.T) {
	store := testfix.OpenStore(t)
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "Fix login race", Author: "tester", Owner: new("agent-2"), Labels: []string{"bug"},
		Metadata: map[string]jsontext.Value{"work.branch": jsontext.Value(`"login-race"`)},
	})
	require.NoError(t, err)
	closed, _, _, err := store.CloseIssue(t.Context(), issue.ID, "done", "tester", "shipped the fix", nil)
	require.NoError(t, err)
	matches := []lookalikeMatch{{issue: closed, score: 0.6, exactTitle: true}}
	reference := api.LookalikeCandidate{
		IssueRef: issueRefFromDB(closed, project.Name), Score: 0.6, ExactTitle: true,
		Metadata: db.JSONBlob("{}"), Labels: []string{},
	}
	withFields := reference
	withFields.ClosedReason, withFields.Owner = new("done"), new("agent-2")
	withFields.Metadata, withFields.Labels = db.JSONBlob(`{"work.branch":"login-race"}`), []string{"bug"}

	restricted := db.WithAuthorizedProjects(t.Context(), []string{project.UID})
	counting := &lookalikeReadCountingStore{Storage: store}
	candidates, err := lookalikeCandidates(restricted, httpd.Config{DB: counting}, project.ID, project.Name, matches)
	require.NoError(t, err)
	assert.Equal(t, []api.LookalikeCandidate{withFields}, candidates)
	assert.Equal(t, lookalikeReadCountingStore{Storage: store, labels: 1}, *counting)

	host := context.WithValue(t.Context(), httpd.HostAccessStateContextKey{},
		&httpd.HostAccessState{Controller: deniedProjectHost{}, Request: httpd.HostAccessRequest{Operation: httpd.HostOperation{ID: "createIssue"}}})
	counting = &lookalikeReadCountingStore{Storage: store}
	candidates, err = lookalikeCandidates(host, httpd.Config{DB: counting}, project.ID, project.Name, matches)
	require.NoError(t, err)
	assert.Equal(t, []api.LookalikeCandidate{reference}, candidates)
	assert.Equal(t, lookalikeReadCountingStore{Storage: store}, *counting)
}

type deniedProjectHost struct{ deniedID int64 }

func (h deniedProjectHost) Authorize(_ context.Context, request httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
	if slices.Contains(request.Operation.ProjectIDs, h.deniedID) {
		return httpd.HostAccessDecision{}, httpd.ErrHostAccessDenied
	}
	return httpd.HostAccessDecision{}, nil
}
