package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

type mcpMoveBeforeWriteStore struct {
	db.Storage
	client      *kataclient.Client
	beforeWrite func()
	afterRead   func()
	// requests records "METHOD path" for each daemon request.
	requestsMu sync.Mutex
	requests   []string
	// healthAPIVersion, when set, replaces the API version /api/v1/health reports.
	healthAPIVersion string
}

func (s *mcpMoveBeforeWriteStore) EditIssueAtomic(ctx context.Context, p db.EditIssueAtomicParams) (db.EditIssueAtomicResult, error) {
	if s.beforeWrite != nil {
		fn := s.beforeWrite
		s.beforeWrite = nil
		fn()
	}
	return s.Storage.EditIssueAtomic(ctx, p)
}
func (s *mcpMoveBeforeWriteStore) ReadCommentGraph(ctx context.Context, q db.CommentGraphQuery) (db.CommentGraphData, error) {
	result, err := s.Storage.ReadCommentGraph(ctx, q)
	if err == nil && s.afterRead != nil {
		fn := s.afterRead
		s.afterRead = nil
		fn()
	}
	return result, err
}

func mcpFixedScopeFixture(t *testing.T) (*sqlitestore.Store, *mcpMoveBeforeWriteStore, *sdkmcp.ClientSession, db.Project, db.Project, db.Project, db.Issue) {
	t.Helper()
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata_db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	source, err := store.CreateProject(t.Context(), "scope-source")
	require.NoError(t, err)
	target, err := store.CreateProject(t.Context(), "scope-target")
	require.NoError(t, err)
	excluded, err := store.CreateProject(t.Context(), "scope-excluded")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "scope-canary", Author: "worker"})
	require.NoError(t, err)
	wrapped := &mcpMoveBeforeWriteStore{Storage: store}
	server := daemon.NewServer(daemon.ServerConfig{DB: wrapped})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	handler := server.Handler()
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wrapped.requestsMu.Lock()
		wrapped.requests = append(wrapped.requests, r.Method+" "+r.URL.Path)
		version := wrapped.healthAPIVersion
		wrapped.requestsMu.Unlock()
		if version == "" || r.URL.Path != "/api/v1/health" {
			handler.ServeHTTP(w, r)
			return
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, r)
		var health map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &health); err != nil {
			t.Errorf("decode health: %v", err)
		}
		health["api_schema_version"] = version
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(health)
	}))
	t.Cleanup(httpServer.Close)
	client, err := kataclient.NewWithHTTPClient(httpServer.URL, httpServer.Client())
	require.NoError(t, err)
	wrapped.client = client
	scope, err := NewAllowlistScope([]ProjectIdentity{{ID: source.ID, UID: source.UID, Name: source.Name}, {ID: target.ID, UID: target.UID, Name: target.Name}})
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{Client: client, Scope: scope, Actor: "worker", Version: "test"})
	return store, wrapped, session, source, target, excluded, issue
}

func TestFixedMCPScopeFiltersBlockingCycles(t *testing.T) {
	store, wrapped, session, source, target, excluded, subject := mcpFixedScopeFixture(t)
	create := func(project db.Project) db.Issue {
		issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Task", Author: "worker"})
		require.NoError(t, err)
		return issue
	}
	visible, peer, hidden := create(target), create(source), create(excluded)
	for _, edge := range [][2]db.Issue{{visible, subject}, {peer, hidden}, {hidden, subject}} {
		_, err := store.CreateLink(t.Context(), db.CreateLinkParams{
			FromIssueID: edge[0].ID, ToIssueID: edge[1].ID, Type: "blocks", Author: "worker",
		})
		require.NoError(t, err)
	}
	out := callAdministrationTool(t, session, "kata_edit", map[string]any{
		"ref":        source.Name + "#" + subject.ShortID,
		"add_blocks": []string{target.Name + "#" + visible.ShortID, source.Name + "#" + peer.ShortID},
	})
	require.Equal(t, true, out["changed"])
	require.NotContains(t, string(mustJSON(t, out)), hidden.UID)
	require.Equal(t, []any{map[string]any{"path": []any{
		map[string]any{"uid": subject.UID, "ref": source.Name + "#" + subject.ShortID, "qualified_ref": source.Name + "#" + subject.ShortID, "status": "open"},
		map[string]any{"uid": visible.UID, "ref": target.Name + "#" + visible.ShortID, "qualified_ref": target.Name + "#" + visible.ShortID, "status": "open"},
	}, "undo": map[string]any{"ref": source.Name + "#" + subject.ShortID, "remove_blocks": []any{target.Name + "#" + visible.ShortID}}}}, out["blocking_cycles"])

	// Only the changed peers need UID lookups. Reusing that filter for
	// the cycle would also fetch the subject and the hidden member.
	wrapped.requestsMu.Lock()
	requests := append([]string(nil), wrapped.requests...)
	wrapped.requestsMu.Unlock()
	for _, member := range []db.Issue{subject, hidden} {
		require.NotContains(t, requests, "GET /api/v1/issues/"+member.UID, "cycle projection must not load issue details")
	}
	undo := callAdministrationTool(t, session, "kata_edit", map[string]any{
		"ref": source.Name + "#" + subject.ShortID, "remove_blocks": []string{target.Name + "#" + visible.ShortID},
	})
	require.Equal(t, true, undo["changed"])

}

func TestBlockingCycleFindsPathWithinMCPStartupScope(t *testing.T) {
	store, _, session, source, target, excluded, subject := mcpFixedScopeFixture(t)
	create := func(project db.Project) db.Issue {
		issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Task", Author: "worker"})
		require.NoError(t, err)
		return issue
	}
	peer, hidden, visible, longer := create(source), create(excluded), create(target), create(target)
	for _, edge := range [][2]db.Issue{{peer, hidden}, {hidden, subject}, {peer, visible}, {visible, longer}, {longer, subject}} {
		_, err := store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: edge[0].ID, ToIssueID: edge[1].ID, Type: "blocks", Author: "worker"})
		require.NoError(t, err)
	}
	out := callAdministrationTool(t, session, "kata_edit", map[string]any{"ref": source.Name + "#" + subject.ShortID, "add_blocks": []string{source.Name + "#" + peer.ShortID}})
	require.Equal(t, true, out["changed"])
	require.NotContains(t, string(mustJSON(t, out)), hidden.UID)
	cycles, ok := out["blocking_cycles"].([]any)
	require.True(t, ok, "visible alternate cycle should be reported")
	require.Len(t, cycles, 1)
	path := cycles[0].(map[string]any)["path"].([]any)
	require.Len(t, path, 4)
	require.Equal(t, visible.UID, path[2].(map[string]any)["uid"])
	require.Equal(t, longer.UID, path[3].(map[string]any)["uid"])
}

func TestBlockingCycleUndoForAddedBlocker(t *testing.T) {
	store, _, session, source, _, _, subject := mcpFixedScopeFixture(t)
	peer, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "Peer", Author: "worker"})
	require.NoError(t, err)
	_, err = store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: subject.ID, ToIssueID: peer.ID, Type: "blocks", Author: "worker"})
	require.NoError(t, err)
	out := callAdministrationTool(t, session, "kata_edit", map[string]any{"ref": source.Name + "#" + subject.ShortID, "add_blocked_by": []string{source.Name + "#" + peer.ShortID}})
	cycles := out["blocking_cycles"].([]any)
	require.Len(t, cycles, 1)
	undo := cycles[0].(map[string]any)["undo"].(map[string]any)
	require.Equal(t, map[string]any{"ref": source.Name + "#" + subject.ShortID, "remove_blocked_by": []any{source.Name + "#" + peer.ShortID}}, undo)
	undone := callAdministrationTool(t, session, "kata_edit", undo)
	require.Equal(t, true, undone["changed"])
}

func TestBlockingCycleRequiresActiveProjectUID(t *testing.T) {
	active := ProjectIdentity{ID: 1, UID: "01HAAAAAAAAAAAAAAAAAAAAAAA", Name: "example"}
	archived := ProjectIdentity{ID: 2, UID: "01HBBBBBBBBBBBBBBBBBBBBBBB", Name: "archived"}
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/projects" {
			t.Errorf("unexpected request for %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		writeJSON(w, map[string]any{"projects": []any{projectJSON(active.ID, active.UID, active.Name)}})
	})
	scope, err := NewAllowlistScope([]ProjectIdentity{active, archived})
	require.NoError(t, err)
	bound, err := NewBoundScope(ProjectIdentity{ID: active.ID, Name: active.Name})
	require.NoError(t, err)
	for _, tc := range []struct {
		scope *Scope
		ref   string
	}{{scope, "example#def2"}, {bound, "def2"}} {
		h := toolHandlers{options: Options{Client: client, Scope: tc.scope}}
		response := &generated.EditIssueResponse{Issue: generated.Issue{UID: "subject"}}
		for _, uid := range []string{active.UID, archived.UID, ""} {
			response.BlockingCycles = append(response.BlockingCycles, generated.BlockingCycle{Path: []generated.BlockingCycleMember{
				{UID: "subject", ShortID: "abc1", QualifiedID: "example#abc1", ProjectUID: active.UID},
				{UID: "peer", ShortID: "def2", QualifiedID: "example#def2", ProjectUID: uid},
			}})
		}
		_, cycles := h.scopedEditLinks(t.Context(), response)
		require.Len(t, cycles, 1)
		require.Equal(t, tc.ref, cycles[0].Path[1].Ref)
	}
}

func mcpMoveOutside(t *testing.T, store db.Storage, source, excluded db.Project, issue db.Issue) {
	t.Helper()
	_, err := store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: excluded.ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)
}
func TestFixedMCPScopeRejectsHistoricalReferenceOutsideCurrentProject(t *testing.T) {
	for _, tool := range []string{"kata_show", "kata_edit", "kata_comment", "kata_notify"} {
		t.Run(tool, func(t *testing.T) {
			store, _, session, source, _, excluded, issue := mcpFixedScopeFixture(t)
			if tool == "kata_notify" {
				callAdministrationTool(t, session, tool, map[string]any{"ref": source.Name + "#" + issue.ShortID, "to": "reviewer", "message": "First request"})
				var err error
				issue, err = store.IssueByID(t.Context(), issue.ID)
				require.NoError(t, err)
			}
			mcpMoveOutside(t, store, source, excluded, issue)
			before, err := store.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			beforeEvent, err := store.MaxEventID(t.Context())
			require.NoError(t, err)
			args := map[string]any{"ref": source.Name + "#" + issue.ShortID}
			if tool == "kata_edit" {
				args["title"] = "forbidden edit"
			}
			if tool == "kata_comment" {
				args["body"] = "forbidden comment"
				args["idempotency_key"] = "scope-comment"
			}
			if tool == "kata_notify" {
				args["to"], args["message"] = "reviewer", "Out of scope request"
			}
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: tool, Arguments: args})
			require.NoError(t, err)
			require.True(t, result.IsError, string(mustJSON(t, result)))
			require.NotContains(t, string(mustJSON(t, result)), "scope-canary")
			got, err := store.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			require.Equal(t, issue.Title, got.Title)
			require.Equal(t, before.Metadata, got.Metadata)
			afterEvent, err := store.MaxEventID(t.Context())
			require.NoError(t, err)
			require.Equal(t, beforeEvent, afterEvent)
			comments, err := store.CommentsByIssue(t.Context(), issue.ID)
			require.NoError(t, err)
			require.Empty(t, comments)
		})
	}
}
func TestFixedMCPScopeRejectsConcurrentMoveDuringMutation(t *testing.T) {
	store, wrapped, session, source, _, excluded, issue := mcpFixedScopeFixture(t)
	wrapped.beforeWrite = func() { mcpMoveOutside(t, store, source, excluded, issue) }
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_edit", Arguments: map[string]any{"ref": source.Name + "#" + issue.ShortID, "title": "forbidden edit"}})
	require.NoError(t, err)
	require.True(t, result.IsError, string(mustJSON(t, result)))
	got, err := store.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Equal(t, issue.Title, got.Title)
	require.Nil(t, wrapped.beforeWrite, "move must occur between MCP preflight and transaction")
}
func TestFixedMCPScopeRejectsConcurrentMoveDuringRead(t *testing.T) {
	store, wrapped, session, source, _, excluded, issue := mcpFixedScopeFixture(t)
	wrapped.afterRead = func() { mcpMoveOutside(t, store, source, excluded, issue) }
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_show", Arguments: map[string]any{"ref": source.Name + "#" + issue.ShortID}})
	require.NoError(t, err)
	require.True(t, result.IsError, string(mustJSON(t, result)))
	require.NotContains(t, string(mustJSON(t, result)), "scope-canary")
	require.Nil(t, wrapped.afterRead, "move must commit before buffered read release")
}
func TestFixedMCPScopeRejectsExcludedMoveDescendant(t *testing.T) {
	store, _, session, source, target, excluded, issue := mcpFixedScopeFixture(t)
	child, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: excluded.ID, Title: "excluded child", Author: "worker", Links: []db.InitialLink{{Type: "parent", ToNumber: issue.ID}}})
	require.NoError(t, err)
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_move", Arguments: map[string]any{"ref": source.Name + "#" + issue.ShortID, "to_project": target.Name}})
	require.NoError(t, err)
	require.True(t, result.IsError, string(mustJSON(t, result)))
	root, err := store.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Equal(t, source.ID, root.ProjectID)
	got, err := store.IssueByID(t.Context(), child.ID)
	require.NoError(t, err)
	require.Equal(t, excluded.ID, got.ProjectID)
}

func TestFixedMCPScopeMovesIncludedDescendants(t *testing.T) {
	store, _, session, source, target, _, issue := mcpFixedScopeFixture(t)
	child, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "included child", Author: "worker", Links: []db.InitialLink{{Type: "parent", ToNumber: issue.ID}}})
	require.NoError(t, err)
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_move", Arguments: map[string]any{"ref": source.Name + "#" + issue.ShortID, "to_project": target.Name}})
	require.NoError(t, err)
	require.False(t, result.IsError, string(mustJSON(t, result)))
	for _, id := range []int64{issue.ID, child.ID} {
		got, err := store.IssueByID(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, target.ID, got.ProjectID)
	}
}

func TestFixedMCPScopeKeepsSharedClientUnrestricted(t *testing.T) {
	_, wrapped, _, _, _, excluded, _ := mcpFixedScopeFixture(t)
	projects, err := wrapped.client.ListProjects(t.Context(), nil)
	require.NoError(t, err)
	var found bool
	for _, project := range projects.Projects {
		if project.UID == excluded.UID {
			found = true
		}
	}
	require.True(t, found, "binding one MCP session must not narrow another user of the original client")
}

func TestFixedMCPScopeLeaseAuthorityRetainsLimits(t *testing.T) {
	for _, outside := range []bool{false, true} {
		t.Run(fmt.Sprint(outside), func(t *testing.T) {
			store, _, session, source, _, excluded, issue := mcpFixedScopeFixture(t)
			if outside {
				mcpMoveOutside(t, store, source, excluded, issue)
			}
			for _, project := range []db.Project{source, excluded} {
				_, err := store.EnableProjectFederation(t.Context(), project.ID, "worker")
				require.NoError(t, err)
			}
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_lease_status", Arguments: map[string]any{"ref": source.Name + "#" + issue.ShortID}})
			require.NoError(t, err)
			require.Equal(t, outside, result.IsError, string(mustJSON(t, result)))
		})
	}
}
