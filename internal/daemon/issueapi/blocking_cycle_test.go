package issueapi

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testfix"
)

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

func TestEditBlockingCyclePostCommitRead(t *testing.T) {
	h := newAuditHistory(t)
	store, project := h.store, h.alpha
	ctx := t.Context()
	a := h.issue(project, "First")
	b := h.issue(project, "Second")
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
			h := newAuditHistory(t)
			store, public, private := h.store, h.alpha, h.beta
			host := denyProjectHost{}
			switch mode {
			case "mixed ID":
				host.deniedID = private.ID
			case "mixed UID":
				host.deniedUID = private.UID
			}
			var chain []db.Issue
			for _, project := range []db.Project{public, private, private, public} {
				issue := h.issue(project, "Task")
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
				visible = h.issue(public, "Alternate")
				// Both hidden branches come first. Refusing one must neither
				// authorize the other nor suppress the later visible path.
				for _, edge := range [][2]int64{{chain[1].ID, chain[3].ID}, {chain[0].ID, visible.ID}, {visible.ID, chain[3].ID}} {
					_, err := store.CreateLink(t.Context(), db.CreateLinkParams{
						FromIssueID: edge[0], ToIssueID: edge[1], Type: "blocks", Author: "tester",
					})
					require.NoError(t, err)
				}
			}
			state := &httpd.HostAccessState{Controller: host, Authorized: true, Request: httpd.HostAccessRequest{
				Operation: httpd.HostOperation{ID: "editIssue", ProjectIDs: []int64{public.ID}, ProjectUIDs: []string{public.UID}},
			}}
			ctx := context.WithValue(db.WithExposedIssues(t.Context()), httpd.HostAccessStateContextKey{}, state)
			in := &api.EditIssueRequest{Ref: chain[3].ShortID}
			in.ProjectID = public.ID
			in.Body.Actor = "tester"
			in.Body.LinksDelta = &api.LinksDelta{AddBlocks: []string{chain[0].ShortID}}
			out, err := editIssueHandler(httpd.Config{DB: store, Broadcaster: httpd.NewEventBroadcaster()})(ctx, in)
			require.NoError(t, err)
			require.True(t, out.Body.Changed)
			assert.Equal(t, []int64{public.ID}, state.Request.Operation.ProjectIDs)
			assert.Equal(t, []string{public.UID}, state.Request.Operation.ProjectUIDs)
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

func (twoProjectHost) Authorize(_ context.Context, request httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
	if len(request.Operation.ProjectUIDs) > 2 {
		return httpd.HostAccessDecision{}, httpd.ErrHostAccessDenied
	}
	return httpd.HostAccessDecision{}, nil
}

func TestEditBlockingCycleRefusedAnswer(t *testing.T) {
	h := newAuditHistory(t)
	store, a, b := h.store, h.alpha, h.beta
	c, err := store.CreateProject(t.Context(), "gamma")
	require.NoError(t, err)
	subject := h.issue(a, "Subject")
	peer := h.issue(a, "Peer")
	first := h.issue(b, "First")
	second := h.issue(c, "Second")
	links := [][2]int64{{peer.ID, first.ID}, {first.ID, second.ID}, {second.ID, subject.ID}}
	delta := &api.LinksDelta{AddBlocks: []string{peer.ShortID}}
	for _, edge := range links {
		_, err := store.CreateLink(t.Context(), db.CreateLinkParams{
			FromIssueID: edge[0], ToIssueID: edge[1], Type: "blocks", Author: "tester",
		})
		require.NoError(t, err)
	}
	state := &httpd.HostAccessState{Controller: twoProjectHost{}, Authorized: true, Request: httpd.HostAccessRequest{
		Operation: httpd.HostOperation{ID: "editIssue", ProjectIDs: []int64{a.ID}, ProjectUIDs: []string{a.UID}},
	}}
	ctx := context.WithValue(db.WithExposedIssues(t.Context()), httpd.HostAccessStateContextKey{}, state)
	in := &api.EditIssueRequest{Ref: subject.ShortID}
	in.ProjectID, in.Body.Actor, in.Body.LinksDelta = a.ID, "tester", delta
	out, err := editIssueHandler(httpd.Config{DB: store, Broadcaster: httpd.NewEventBroadcaster()})(ctx, in)
	require.NoError(t, err)
	require.True(t, out.Body.Changed)
	assert.Empty(t, out.Body.BlockingCycles)
	assert.NotContains(t, db.ExposedIssues(ctx), first.ID)
	assert.NotContains(t, db.ExposedIssues(ctx), second.ID)
}

func TestEditBlockingCycleScopedResponse(t *testing.T) {
	h := newAuditHistory(t)
	store, project := h.store, h.alpha
	root := h.issue(project, "Root")
	peer := h.childOf(root, "Peer")
	probe := h.childOf(root, "Dead end")
	member := h.childOf(root, "On path")
	for _, edge := range [][2]int64{{probe.ID, root.ID}, {member.ID, root.ID}, {peer.ID, member.ID}} {
		_, err := store.CreateLink(t.Context(), db.CreateLinkParams{
			FromIssueID: edge[0], ToIssueID: edge[1], Type: "blocks", Author: "worker-a",
		})
		require.NoError(t, err)
	}
	token := testfix.CreateScopedToken(t, store, project, root)
	ctx := db.WithIssueScopeTargets(httpd.WithPrincipal(t.Context(), httpd.PrincipalFromAPIToken(token)))
	counted := &cycleScopeStore{Storage: store}
	in := &api.EditIssueRequest{Ref: root.ShortID}
	in.ProjectID = project.ID
	in.Body.Actor = "worker-a"
	in.Body.LinksDelta = &api.LinksDelta{AddBlocks: []string{peer.ShortID}}
	out, err := editIssueHandler(httpd.Config{DB: counted, Broadcaster: httpd.NewEventBroadcaster()})(ctx, in)
	require.NoError(t, err)
	require.True(t, out.Body.Changed)
	require.Len(t, out.Body.BlockingCycles, 1)
	assert.Equal(t, 1, counted.membershipReads, "events and cycles share the allowed issue set")

	assert.NotContains(t, db.IssueScopeTargets(ctx), probe.ID)
	assert.Contains(t, db.IssueScopeTargets(ctx), member.ID)
}

type cycleScopeStore struct {
	db.Storage
	membershipReads int
}

func (s *cycleScopeStore) IssueScopedMembers(ctx context.Context, scope db.APITokenScope) ([]db.Issue, error) {
	s.membershipReads++
	return s.Storage.IssueScopedMembers(ctx, scope)
}

type denyProjectHost struct {
	deniedID  int64
	deniedUID string
}

func (h denyProjectHost) Authorize(_ context.Context, request httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
	if slices.Contains(request.Operation.ProjectIDs, h.deniedID) || (h.deniedUID != "" && slices.Contains(request.Operation.ProjectUIDs, h.deniedUID)) {
		return httpd.HostAccessDecision{}, httpd.ErrHostAccessDenied
	}
	return httpd.HostAccessDecision{}, nil
}
