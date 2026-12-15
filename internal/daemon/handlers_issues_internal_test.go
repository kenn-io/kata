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

func TestEditBlockingCyclePostCommitRead(t *testing.T) {
	store, project, _ := auditRenderStore(t)
	ctx := t.Context()
	a, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "First", Author: "tester"})
	require.NoError(t, err)
	b, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Second", Author: "tester"})
	require.NoError(t, err)
	_, err = store.CreateLink(ctx, db.CreateLinkParams{FromIssueID: a.ID, ToIssueID: b.ID, Type: "blocks", Author: "tester"})
	require.NoError(t, err)
	result, err := store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: b.ID, Actor: "tester", AddBlocks: []int64{a.ID}})
	require.NoError(t, err)
	require.Len(t, blockingCyclesForEdit(ctx, store, result, nil), 1)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	assert.Empty(t, blockingCyclesForEdit(canceled, store, result, nil))

	// A concurrent removal leaves a return path but no longer a cycle.
	_, err = store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: b.ID, Actor: "tester", RemoveBlocks: []int64{a.ID}})
	require.NoError(t, err)
	assert.Empty(t, blockingCyclesForEdit(ctx, store, result, nil))
}

func TestEditBlockingCycleHostAccess(t *testing.T) {
	for _, mode := range []string{"allow", "deny ID", "deny UID", "mixed ID", "mixed UID"} {
		t.Run(mode, func(t *testing.T) {
			store, public, private := auditRenderStore(t)
			host := denyProjectHost{}
			switch mode {
			case "deny ID", "mixed ID":
				host.deniedID = private.ID
			case "deny UID", "mixed UID":
				host.deniedUID = private.UID
			}
			var chain []db.Issue
			for _, project := range []db.Project{public, private, private, public} {
				issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Task", Author: "tester"})
				require.NoError(t, err)
				if len(chain) > 0 {
					_, err := store.CreateLink(t.Context(), db.CreateLinkParams{
						FromIssueID: chain[len(chain)-1].ID, ToIssueID: issue.ID, Type: "blocks", Author: "tester",
					})
					require.NoError(t, err)
				}
				chain = append(chain, issue)
			}
			var visible db.Issue
			if strings.HasPrefix(mode, "mixed") {
				var err error
				visible, _, err = store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: public.ID, Title: "Alternate", Author: "tester"})
				require.NoError(t, err)
				// Both hidden branches come first. Refusing one must neither
				// authorize the other nor suppress the later visible path.
				for _, edge := range [][2]int64{{chain[0].ID, chain[2].ID}, {chain[0].ID, visible.ID}, {visible.ID, chain[3].ID}} {
					_, err := store.CreateLink(t.Context(), db.CreateLinkParams{
						FromIssueID: edge[0], ToIssueID: edge[1], Type: "blocks", Author: "tester",
					})
					require.NoError(t, err)
				}
			}
			state := &hostAccessState{controller: host, authorized: true, request: HostAccessRequest{
				Operation: HostOperation{ID: "editIssue", ProjectIDs: []int64{public.ID}, ProjectUIDs: []string{public.UID}},
			}}
			ctx := context.WithValue(t.Context(), hostAccessStateContextKey{}, state)
			in := &api.EditIssueRequest{Ref: chain[3].ShortID}
			in.ProjectID = public.ID
			in.Body.Actor = "tester"
			in.Body.LinksDelta = &api.LinksDelta{AddBlocks: []string{chain[0].ShortID}}
			out, err := editIssueHandler(ServerConfig{DB: store, Broadcaster: NewEventBroadcaster()})(ctx, in)
			require.NoError(t, err)
			require.True(t, out.Body.Changed)
			assert.Equal(t, []int64{public.ID}, state.request.Operation.ProjectIDs)
			assert.Equal(t, []string{public.UID}, state.request.Operation.ProjectUIDs)
			if visible.ID != 0 {
				require.Len(t, out.Body.BlockingCycles, 1)
				path := out.Body.BlockingCycles[0].Path
				require.Len(t, path, 3)
				assert.Equal(t, visible.UID, path[2].UID)
				return
			}
			if mode != "allow" {
				assert.Empty(t, out.Body.BlockingCycles)
				return
			}
			require.Len(t, out.Body.BlockingCycles, 1)
			path := out.Body.BlockingCycles[0].Path
			require.Len(t, path, 4)
			assert.Equal(t, private.Name+"#"+chain[1].ShortID, path[2].QualifiedID)
		})
	}
}

type blockingCycleStore struct {
	db.Storage
	extra                 []db.Link
	issueReads, linkReads int
}

func (s *blockingCycleStore) IssueByID(_ context.Context, id int64) (db.Issue, error) {
	s.issueReads++
	return db.Issue{ID: id, UID: fmt.Sprint(id), ProjectID: 1, Status: "open"}, nil
}

func (s *blockingCycleStore) ProjectByID(context.Context, int64) (db.Project, error) {
	return db.Project{ID: 1, Name: "example"}, nil
}

func cycleTestLink(from, to int64) db.Link {
	return db.Link{Type: "blocks", FromIssueID: from, ToIssueID: to, FromIssueUID: fmt.Sprint(from), ToIssueUID: fmt.Sprint(to)}
}

func (s *blockingCycleStore) LinksByIssue(_ context.Context, id int64) ([]db.Link, error) {
	s.linkReads++
	// Materialize only the requested neighbors in the chain 1 → … → 1001.
	var links []db.Link
	if id > 1 && id <= 1001 {
		links = append(links, cycleTestLink(id-1, id))
	}
	if id <= 1000 {
		links = append(links, cycleTestLink(id, id+1))
	}
	for _, link := range s.extra {
		if link.FromIssueID == id || link.ToIssueID == id {
			links = append(links, link)
		}
	}
	return links, nil
}

func TestEditBlockingCycleReadBudget(t *testing.T) {
	store := &blockingCycleStore{}
	result := db.EditIssueAtomicResult{Issue: db.Issue{ID: 1, UID: "1", ProjectID: 1, Status: "open"}}
	result.Changes.BlocksAdded = []db.PeerIdentity{{UID: "2", Status: "open"}}
	check := func(name string, cycles, maxReads int) {
		t.Helper()
		store.issueReads, store.linkReads = 0, 0
		got := blockingCyclesForEdit(t.Context(), store, result, nil)
		t.Logf("%s: %d issue reads, %d link reads", name, store.issueReads, store.linkReads)
		assert.Len(t, got, cycles)
		assert.LessOrEqual(t, store.issueReads, maxReads)
		assert.LessOrEqual(t, store.linkReads, maxReads+1)
	}
	check("no incoming link", 0, 0)
	store.extra = append(store.extra, cycleTestLink(1002, 1))
	check("long chain", 0, 256)
	store.extra = append(store.extra, cycleTestLink(1, 3))
	result.Changes.BlocksAdded = append(result.Changes.BlocksAdded, db.PeerIdentity{UID: "3", Status: "open"})
	check("two additions", 0, 256)
	store.extra = append(store.extra, cycleTestLink(30, 1))
	check("two short cycles", 2, 30)
}

type cycleScopeStore struct {
	db.Storage
	membershipReads int
}

func (s *cycleScopeStore) IssueScopedMembers(ctx context.Context, scope db.APITokenScope) ([]db.Issue, error) {
	s.membershipReads++
	return s.Storage.IssueScopedMembers(ctx, scope)
}

func TestEditBlockingCycleSharesEventScope(t *testing.T) {
	store, project, _ := auditRenderStore(t)
	root, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Root", Author: "tester"})
	require.NoError(t, err)
	child, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Child", Author: "tester"})
	require.NoError(t, err)
	for _, kind := range []string{"parent", "blocks"} {
		_, err := store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: child.ID, ToIssueID: root.ID, Type: kind, Author: "tester"})
		require.NoError(t, err)
	}
	expires := time.Now().UTC().Add(time.Hour)
	token, _, err := store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "worker-token", Actor: "tester", AdminActor: db.BootstrapActor, ExpiresAt: &expires,
		Scope: &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID},
	})
	require.NoError(t, err)
	ctx := WithPrincipal(t.Context(), Principal{
		Kind: PrincipalDBToken, Actor: token.Actor, TokenID: token.ID, Scope: token.Scope, ExpiresAt: token.ExpiresAt,
	})
	counted := &cycleScopeStore{Storage: store}
	in := &api.EditIssueRequest{Ref: root.ShortID}
	in.ProjectID = project.ID
	in.Body.Actor = "tester"
	in.Body.LinksDelta = &api.LinksDelta{AddBlocks: []string{child.ShortID}}
	out, err := editIssueHandler(ServerConfig{DB: counted, Broadcaster: NewEventBroadcaster()})(ctx, in)
	require.NoError(t, err)
	require.Len(t, out.Body.BlockingCycles, 1)
	assert.Equal(t, 1, counted.membershipReads)
}

type lookalikeQueryRecordingStore struct {
	lookalikeCandidateStore
	query      string
	titleQuery string
	titleBody  string
}

func (s *lookalikeQueryRecordingStore) SearchFTSAny(_ context.Context, params db.SearchFTSParams) ([]db.SearchCandidate, error) {
	s.query = params.Query
	s.titleQuery = params.TitleQuery
	s.titleBody = params.TitleBody
	return nil, nil
}

func TestRunLookalikeCheckBoundsSearchQuery(t *testing.T) {
	store := &lookalikeQueryRecordingStore{}
	in := &api.CreateIssueRequest{ProjectID: 7}
	in.Body.Title = "full issue title"
	in.Body.Body = strings.Repeat("界", 499) + "留 discard-this-suffix"

	err := runLookalikeCheck(t.Context(), ServerConfig{DB: store}, in, "example-project")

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

	err = runLookalikeCheck(t.Context(), ServerConfig{DB: store}, in, "example-project")

	require.NoError(t, err)
	assert.Contains(t, store.query, "plain body")
	assert.Equal(t, "plain body", store.titleBody)
	assert.Contains(t, store.query, "留")
	assert.NotContains(t, store.query, "discarded-title-suffix")
	assert.Equal(t, strings.Repeat("界", 499)+"留", store.titleQuery)
	assert.True(t, utf8.ValidString(store.query))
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

func TestRunLookalikeCheckExactTitleGate(t *testing.T) {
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
		{"title past search prefix", strings.Repeat("x", 501), 0, 0, true, 20},
		{"twenty qualifying FTS hits", "Inventory page crashes", 20, 20, false, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := &api.CreateIssueRequest{ProjectID: 7}
			in.Body.Title = tc.title
			in.Body.Body = "apples bananas cherries dates elderberries figs grapes hazelnuts"
			scope := &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: "01HAAAAAAAAAAAAAAAAAAAAAAA", RootIssueUID: "01HBBBBBBBBBBBBBBBBBBBBBBB"}
			ctx := WithPrincipal(t.Context(), Principal{Kind: PrincipalDBToken, Scope: scope})
			store := &lookalikeCandidateStore{}
			for i := range tc.hits {
				body := "apples"
				if i < tc.qualifying {
					body = in.Body.Body
					if i == 0 {
						body = ""
					}
				}
				store.candidates = append(store.candidates, db.SearchCandidate{Issue: db.Issue{UID: fmt.Sprintf("fts-%d", i), Title: tc.title, Body: body}})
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
				rows := make([]db.Issue, 20)
				for i := range rows {
					rows[i] = db.Issue{UID: fmt.Sprintf("exact-%d", i), Title: tc.title}
				}
				if len(store.candidates) > 0 {
					rows[0] = store.candidates[0].Issue
				}
				return rows, nil
			}
			err := runLookalikeCheck(ctx, ServerConfig{DB: store}, in, "example-project")
			if tc.lookup {
				assert.Equal(t, 1, calls)
			} else {
				assert.Zero(t, calls)
			}
			if tc.wantCandidates == 0 {
				require.NoError(t, err)
				return
			}
			var apiErr *api.APIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, "duplicate_candidates", apiErr.Code)
			matches := apiErr.Data["candidates"].([]map[string]any)
			assert.Len(t, matches, tc.wantCandidates)
			seen := map[any]bool{}
			for _, match := range matches {
				assert.False(t, seen[match["uid"]], "duplicate candidate %v", match["uid"])
				seen[match["uid"]] = true
			}
		})
	}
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

func TestRunLookalikeCheckConflictMessageCountsClosedCandidates(t *testing.T) {
	title := "printer jams on tray two"
	body := "paper path sensor reports a jam after pickup"
	in := &api.CreateIssueRequest{ProjectID: 3}
	in.Body.Title = title
	in.Body.Body = body

	t.Run("single closed candidate", func(t *testing.T) {
		store := &lookalikeCandidateStore{candidates: []db.SearchCandidate{
			closedLookalike(title, body, "01J5EXAMPLE000000000000EXA"),
		}}

		err := runLookalikeCheck(t.Context(), ServerConfig{DB: store}, in, "example-project")

		require.Error(t, err)
		var apiErr *api.APIError
		require.ErrorAs(t, err, &apiErr)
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

		err := runLookalikeCheck(t.Context(), ServerConfig{DB: store}, in, "example-project")

		require.Error(t, err)
		var apiErr *api.APIError
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, 409, apiErr.Status)
		assert.Equal(t, "2 existing issues match this title", apiErr.Message)
		assert.NotContains(t, apiErr.Message, "open")
	})
}
