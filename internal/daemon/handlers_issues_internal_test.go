package daemon

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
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
	a := createScopedAuthIssue(t, store, project.ID, "First", nil)
	b := createScopedAuthIssue(t, store, project.ID, "Second", nil)
	_, err := store.CreateLink(ctx, db.CreateLinkParams{FromIssueID: a.ID, ToIssueID: b.ID, Type: "blocks", Author: "tester"})
	require.NoError(t, err)
	result, err := store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: b.ID, Actor: "tester", AddBlocks: []int64{a.ID}})
	require.NoError(t, err)
	require.Len(t, blockingCyclesForEdit(ctx, store, result, nil), 1)

	// A concurrent removal leaves a return path but no longer a cycle.
	_, err = store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: b.ID, Actor: "tester", RemoveBlocks: []int64{a.ID}})
	require.NoError(t, err)
	assert.Empty(t, blockingCyclesForEdit(ctx, store, result, nil))
}

func TestEditBlockingCycleHostAccess(t *testing.T) {
	for _, mode := range []string{"allow", "mixed ID", "mixed UID"} {
		t.Run(mode, func(t *testing.T) {
			store, public, private := auditRenderStore(t)
			host := denyProjectHost{}
			switch mode {
			case "mixed ID":
				host.deniedID = private.ID
			case "mixed UID":
				host.deniedUID = private.UID
			}
			var chain []db.Issue
			for _, project := range []db.Project{public, private, private, public} {
				issue := createScopedAuthIssue(t, store, project.ID, "Task", nil)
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
				visible = createScopedAuthIssue(t, store, public.ID, "Alternate", nil)
				// Both hidden branches come first. Refusing one must neither
				// authorize the other nor suppress the later visible path.
				for _, edge := range [][2]int64{{chain[1].ID, chain[3].ID}, {chain[0].ID, visible.ID}, {visible.ID, chain[3].ID}} {
					_, err := store.CreateLink(t.Context(), db.CreateLinkParams{
						FromIssueID: edge[0], ToIssueID: edge[1], Type: "blocks", Author: "tester",
					})
					require.NoError(t, err)
				}
			}
			state := &hostAccessState{controller: host, authorized: true, request: HostAccessRequest{
				Operation: HostOperation{ID: "editIssue", ProjectIDs: []int64{public.ID}, ProjectUIDs: []string{public.UID}},
			}}
			ctx := context.WithValue(db.WithExposedIssues(t.Context()), hostAccessStateContextKey{}, state)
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
				assert.ElementsMatch(t, []int64{chain[0].ID, chain[3].ID, visible.ID}, db.ExposedIssues(ctx))
				return
			}
			require.Len(t, out.Body.BlockingCycles, 1)
			path := out.Body.BlockingCycles[0].Path
			require.Len(t, path, 4)
			assert.Equal(t, private.Name+"#"+chain[1].ShortID, path[2].QualifiedID)
			assert.Equal(t, private.UID, path[2].ProjectUID)
			assert.Equal(t, public.UID, path[0].ProjectUID)
		})
	}
}

type twoProjectHost struct{}

func (twoProjectHost) Authorize(_ context.Context, request HostAccessRequest) (HostAccessDecision, error) {
	if len(request.Operation.ProjectUIDs) > 2 {
		return HostAccessDecision{}, ErrHostAccessDenied
	}
	return HostAccessDecision{}, nil
}

func TestEditBlockingCycleCombinedHostScope(t *testing.T) {
	for _, separate := range []bool{false, true} {
		t.Run(fmt.Sprintf("separate paths=%t", separate), func(t *testing.T) {
			store, a, b := auditRenderStore(t)
			c, err := store.CreateProject(t.Context(), "gamma")
			require.NoError(t, err)
			subject := createScopedAuthIssue(t, store, a.ID, "Subject", nil)
			peer := createScopedAuthIssue(t, store, a.ID, "Peer", nil)
			first := createScopedAuthIssue(t, store, b.ID, "First", nil)
			second := createScopedAuthIssue(t, store, c.ID, "Second", nil)
			links := [][2]int64{{peer.ID, first.ID}, {first.ID, second.ID}, {second.ID, subject.ID}}
			delta := &api.LinksDelta{AddBlocks: []string{peer.ShortID}}
			if separate {
				other := createScopedAuthIssue(t, store, a.ID, "Other", nil)
				links = [][2]int64{{subject.ID, first.ID}, {first.ID, other.ID}, {peer.ID, second.ID}, {second.ID, subject.ID}}
				delta.AddBlockedBy = []string{other.ShortID}
			}
			for _, edge := range links {
				_, err := store.CreateLink(t.Context(), db.CreateLinkParams{
					FromIssueID: edge[0], ToIssueID: edge[1], Type: "blocks", Author: "tester",
				})
				require.NoError(t, err)
			}
			state := &hostAccessState{controller: twoProjectHost{}, authorized: true, request: HostAccessRequest{
				Operation: HostOperation{ID: "editIssue", ProjectIDs: []int64{a.ID}, ProjectUIDs: []string{a.UID}},
			}}
			ctx := context.WithValue(db.WithExposedIssues(t.Context()), hostAccessStateContextKey{}, state)
			in := &api.EditIssueRequest{Ref: subject.ShortID}
			in.ProjectID, in.Body.Actor, in.Body.LinksDelta = a.ID, "tester", delta
			out, err := editIssueHandler(ServerConfig{DB: store, Broadcaster: NewEventBroadcaster()})(ctx, in)
			require.NoError(t, err)
			require.True(t, out.Body.Changed)
			if separate {
				require.Len(t, out.Body.BlockingCycles, 1)
				assert.Contains(t, db.ExposedIssues(ctx), first.ID)
			} else {
				assert.Empty(t, out.Body.BlockingCycles)
				assert.NotContains(t, db.ExposedIssues(ctx), first.ID)
			}
			assert.NotContains(t, db.ExposedIssues(ctx), second.ID)
		})
	}
}

func TestEditBlockingCycleFindsAuthorizedAlternatePath(t *testing.T) {
	store, a, b := auditRenderStore(t)
	c, err := store.CreateProject(t.Context(), "gamma")
	require.NoError(t, err)
	subject := createScopedAuthIssue(t, store, a.ID, "Subject", nil)
	peer := createScopedAuthIssue(t, store, a.ID, "Peer", nil)
	shared := createScopedAuthIssue(t, store, b.ID, "Shared", nil)
	denied := createScopedAuthIssue(t, store, c.ID, "Denied combination", nil)
	alternate := createScopedAuthIssue(t, store, b.ID, "Alternate", nil)
	second := createScopedAuthIssue(t, store, b.ID, "Second alternate", nil)
	for _, edge := range [][2]int64{{peer.ID, shared.ID}, {shared.ID, denied.ID}, {denied.ID, subject.ID}, {shared.ID, alternate.ID}, {alternate.ID, second.ID}, {second.ID, subject.ID}} {
		_, err := store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: edge[0], ToIssueID: edge[1], Type: "blocks", Author: "tester"})
		require.NoError(t, err)
	}
	state := &hostAccessState{controller: twoProjectHost{}, authorized: true, request: HostAccessRequest{Operation: HostOperation{ID: "editIssue", ProjectIDs: []int64{a.ID}, ProjectUIDs: []string{a.UID}}}}
	ctx := context.WithValue(db.WithExposedIssues(t.Context()), hostAccessStateContextKey{}, state)
	in := &api.EditIssueRequest{Ref: subject.ShortID}
	in.ProjectID, in.Body.Actor = a.ID, "tester"
	in.Body.LinksDelta = &api.LinksDelta{AddBlocks: []string{peer.ShortID}}
	out, err := editIssueHandler(ServerConfig{DB: store, Broadcaster: NewEventBroadcaster()})(ctx, in)
	require.NoError(t, err)
	require.Len(t, out.Body.BlockingCycles, 1)
	assert.Equal(t, alternate.UID, out.Body.BlockingCycles[0].Path[3].UID)
	assert.NotContains(t, db.ExposedIssues(ctx), denied.ID)
}

type blockingCycleStore struct {
	db.Storage
	extra                 []db.Link
	issueReads, linkReads int
	onLinkRead            func(int64)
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
	if s.onLinkRead != nil {
		s.onLinkRead(id)
	}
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

func TestEditBlockingCycleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The new peer has an outgoing edge but no path back to the subject.
		store := &blockingCycleStore{
			onLinkRead: func(int64) { time.Sleep(6 * time.Millisecond) },
			extra:      []db.Link{cycleTestLink(1001, 1002), cycleTestLink(1002, 1003)},
		}
		result := db.EditIssueAtomicResult{Issue: db.Issue{ID: 1001, UID: "1001", ProjectID: 1, Status: "open"}}
		result.Changes.BlocksAdded = []db.PeerIdentity{{UID: "1002", Status: "open"}}
		assert.Empty(t, blockingCyclesForEdit(t.Context(), store, result, nil))
		// At 6 ms per read, the one-second deadline expires during read 167.
		assert.LessOrEqual(t, store.linkReads, 167)
	})
}

func TestEditBlockingCycleRetainsCompletedPathOnTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &blockingCycleStore{
			onLinkRead: func(int64) { time.Sleep(6 * time.Millisecond) },
			extra:      []db.Link{cycleTestLink(2, 1), cycleTestLink(1, 1001)},
		}
		for id := int64(3); id <= 1001; id++ {
			store.extra = append(store.extra, cycleTestLink(id, id-1))
		}
		result := db.EditIssueAtomicResult{Issue: db.Issue{ID: 1, UID: "1", ProjectID: 1, Status: "open"}}
		result.Changes.BlocksAdded = []db.PeerIdentity{{UID: "2", Status: "open"}, {UID: "1001", Status: "open"}}
		cycles := blockingCyclesForEdit(t.Context(), store, result, nil)
		require.Len(t, cycles, 1, "a later timeout must not erase an already found cycle")
		require.Len(t, cycles[0].Path, 2)
		assert.Equal(t, "2", cycles[0].Path[1].UID)
	})
}

func TestEditBlockingCycleTraversal(t *testing.T) {
	store := &blockingCycleStore{}
	result := db.EditIssueAtomicResult{Issue: db.Issue{ID: 1, UID: "1", ProjectID: 1, Status: "open"}}
	result.Changes.BlocksAdded = []db.PeerIdentity{{UID: "2", Status: "open"}}
	check := func(name string, cycles, maxIssues, maxLinks int) {
		t.Helper()
		store.issueReads, store.linkReads = 0, 0
		got := blockingCyclesForEdit(t.Context(), store, result, nil)
		t.Logf("%s: %d issue reads, %d link reads", name, store.issueReads, store.linkReads)
		assert.Len(t, got, cycles)
		assert.LessOrEqual(t, store.issueReads, maxIssues, name)
		assert.LessOrEqual(t, store.linkReads, maxLinks, name)
	}
	check("no incoming link", 0, 0, 2)
	result.Issue.ID, result.Issue.UID = 1000, "1000"
	result.Changes.BlocksAdded = []db.PeerIdentity{{UID: "1001", Status: "open"}}
	check("append a leaf", 0, 0, 2)
	result.Issue.ID, result.Issue.UID = 2, "2"
	result.Changes.BlocksAdded = nil
	result.Changes.BlockedByAdded = []db.PeerIdentity{{UID: "1", Status: "open"}}
	check("prepend a leaf", 0, 0, 2)
	result.Issue.ID, result.Issue.UID = 1, "1"
	result.Changes.BlockedByAdded = nil
	result.Changes.BlocksAdded = []db.PeerIdentity{{UID: "2", Status: "open"}}
	store.extra = append(store.extra, cycleTestLink(1002, 1))
	check("only incoming branch needed", 0, 1, 3)
	store.extra = append(store.extra, cycleTestLink(1, 3))
	result.Changes.BlocksAdded = append(result.Changes.BlocksAdded, db.PeerIdentity{UID: "3", Status: "open"})
	check("two additions share the incoming branch", 0, 1, 4)
	store.extra = append(store.extra, cycleTestLink(30, 1))
	check("two short cycles", 2, 30, 31)
	result.Changes.BlocksAdded = nil
	result.Changes.BlockedByAdded = []db.PeerIdentity{{UID: "30", Status: "open"}}
	check("stop at the last target", 1, 29, 30)
	result.Changes.BlockedByAdded = append(result.Changes.BlockedByAdded, db.PeerIdentity{UID: "1002", Status: "open"})
	check("ignore a leaf alongside a short cycle", 1, 29, 31)
	store.extra = append(store.extra, cycleTestLink(1001, 1))
	result.Changes.BlockedByAdded = append(result.Changes.BlockedByAdded, db.PeerIdentity{UID: "1001", Status: "open"})
	check("short and long cycles", 2, 1000, 1002)
	// Cancellation after reaching 30 discards the partial advisory.
	canceled, cancel := context.WithCancel(t.Context())
	defer cancel()
	store.onLinkRead = func(id int64) {
		if id == 31 {
			cancel()
		}
	}
	store.linkReads = 0
	assert.Empty(t, blockingCyclesForEdit(canceled, store, result, nil))
	assert.Less(t, store.linkReads, 40)
	store.linkReads = 0
	assert.Empty(t, blockingCyclesForEdit(canceled, store, result, nil))
	assert.Zero(t, store.linkReads)
}

func TestEditBlockingCycleScopedResponse(t *testing.T) {
	store, project, _ := auditRenderStore(t)
	root := createScopedAuthIssue(t, store, project.ID, "Root", nil)
	peer := createScopedAuthIssue(t, store, project.ID, "Peer", &root)
	probe := createScopedAuthIssue(t, store, project.ID, "Dead end", &root)
	member := createScopedAuthIssue(t, store, project.ID, "On path", &root)
	for _, edge := range [][2]int64{{probe.ID, root.ID}, {member.ID, root.ID}, {peer.ID, member.ID}} {
		_, err := store.CreateLink(t.Context(), db.CreateLinkParams{
			FromIssueID: edge[0], ToIssueID: edge[1], Type: "blocks", Author: "worker-a",
		})
		require.NoError(t, err)
	}
	ctx := db.WithIssueScopeTargets(withScopedAuthorizationTestPrincipal(t, store, project, root))
	counted := &cycleScopeStore{Storage: store}
	in := &api.EditIssueRequest{Ref: root.ShortID}
	in.ProjectID = project.ID
	in.Body.Actor = "worker-a"
	in.Body.LinksDelta = &api.LinksDelta{AddBlocks: []string{peer.ShortID}}
	out, err := editIssueHandler(ServerConfig{DB: counted, Broadcaster: NewEventBroadcaster()})(ctx, in)
	require.NoError(t, err)
	require.True(t, out.Body.Changed)
	require.Len(t, out.Body.BlockingCycles, 1)
	assert.Equal(t, 1, counted.membershipReads, "events and cycles share the allowed issue set")

	// Move a discarded probe out of scope between commit and response release.
	detach := func(issue db.Issue) {
		t.Helper()
		_, err := store.EditIssueAtomic(t.Context(), db.EditIssueAtomicParams{
			IssueID: issue.ID, Actor: "coordinator", RemoveParent: &root.ID,
		})
		require.NoError(t, err)
	}
	detach(probe)
	scope := issueScopeFromContext(ctx)
	require.NotNil(t, scope)
	require.NoError(t, validateScopedResponse(ctx, store, *scope))
	detach(member)
	var denied *api.APIError
	require.ErrorAs(t, validateScopedResponse(ctx, store, *scope), &denied)
	require.Equal(t, 404, denied.Status)
}

type cycleScopeStore struct {
	db.Storage
	membershipReads int
}

func (s *cycleScopeStore) IssueScopedMembers(ctx context.Context, scope db.APITokenScope) ([]db.Issue, error) {
	s.membershipReads++
	return s.Storage.IssueScopedMembers(ctx, scope)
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
