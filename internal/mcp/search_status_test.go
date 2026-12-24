package mcpserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestMCPSearchStatusCompatibilityAndForwarding(t *testing.T) {
	for _, version := range []string{"", "invalid", "0.18.0", "0.19.0", "0.20.0"} {
		t.Run(version, func(t *testing.T) {
			var searches atomic.Int32
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/health" {
					writeJSON(w, map[string]any{"ok": true, "api_schema_version": version})
					return
				}
				if strings.HasSuffix(r.URL.Path, "/search") {
					searches.Add(1)
					assert.Equal(t, "closed", r.URL.Query().Get("status"))
					assert.Equal(t, "4", r.URL.Query().Get("limit"))
					assert.Equal(t, "bug", r.URL.Query().Get("label"))
				}
				_, _ = w.Write(daemonResponse(r))
			}))
			t.Cleanup(daemon.Close)
			client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
			require.NoError(t, err)
			session := connectTestServerWithClient(t, client)
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_search", Arguments: map[string]any{"query": "work", "status": "closed", "limit": 3, "labels": []string{"bug"}}})
			require.NoError(t, err)
			if version == "0.20.0" {
				require.False(t, result.IsError, "%s", mustJSON(t, result))
				assert.EqualValues(t, 1, searches.Load())
			} else {
				require.True(t, result.IsError)
				assert.Contains(t, string(mustJSON(t, result)), "requires daemon API 0.20.0 or newer")
				assert.Zero(t, searches.Load())
			}
		})
	}
}

func TestMCPSearchStatusRejectsInvalidExplicitValues(t *testing.T) {
	var searches atomic.Int32
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/search") {
			searches.Add(1)
		}
		_, _ = w.Write(daemonResponse(r))
	}))
	t.Cleanup(daemon.Close)
	client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
	require.NoError(t, err)
	session := connectTestServerWithClient(t, client)
	for _, status := range []string{"", " ", "OPEN", "all", "pending"} {
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_search", Arguments: map[string]any{"query": "work", "status": status}})
		require.NoError(t, err)
		require.True(t, result.IsError, "status=%q", status)
	}
	assert.Zero(t, searches.Load())
}

func TestMCPSearchProjectIncludeDeleted(t *testing.T) {
	var searches atomic.Int32
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/search") {
			searches.Add(1)
			assert.Contains(t, r.URL.Path, "/projects/")
			assert.Equal(t, "true", r.URL.Query().Get("include_deleted"))
		}
		_, _ = w.Write(daemonResponse(r))
	}))
	t.Cleanup(daemon.Close)
	client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
	require.NoError(t, err)
	session := connectTestServerWithClient(t, client)
	callWorkflowTool(t, session, "kata_search", map[string]any{"query": "work", "include_deleted": true})
	assert.EqualValues(t, 1, searches.Load())
}

func TestMCPSearchAll(t *testing.T) {
	projects := []ProjectIdentity{
		{ID: 1, UID: "01HAAAAAAAAAAAAAAAAAAAAAAA", Name: "spoke-project"},
		{ID: 2, UID: "01HBBBBBBBBBBBBBBBBBBBBBBB", Name: "hub-project"},
	}
	scope, err := NewAllowlistScope(projects)
	require.NoError(t, err)
	var global, local, catalog atomic.Int32
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			writeJSON(w, map[string]any{"ok": true, "api_schema_version": "0.157.0"})
		case "/api/v1/projects":
			catalog.Add(1)
			writeJSON(w, map[string]any{"projects": []any{projectJSON(1, projects[0].UID, projects[0].Name), projectJSON(2, projects[1].UID, projects[1].Name)}})
		case "/api/v1/search":
			global.Add(1)
			q := r.URL.Query()
			if q.Get("q") == "catalog" {
				assert.Empty(t, q["project_ids"])
				results := []any{map[string]any{"issue": issueJSON(3, "new-project", "new1"), "project_name": "new-project", "qualified_id": "new-project#new1", "score": 1, "matched_in": []string{"title"}}}
				if q.Get("include_deleted") == "true" {
					deleted := issueJSON(3, "new-project", "del1")
					deleted["id"] = 4
					deleted["uid"] = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
					deleted["deleted_at"] = "2026-08-12T00:00:00Z"
					results = append(results, map[string]any{"issue": deleted, "project_name": "new-project", "qualified_id": "new-project#del1", "score": 1, "matched_in": []string{"title"}})
				}
				writeJSON(w, map[string]any{"mode": "lexical", "complete": true, "results": results})
				return
			}
			assert.ElementsMatch(t, []string{"1", "2"}, q["project_ids"])
			assert.Equal(t, "lexical", q.Get("mode"))
			assert.Equal(t, "open", q.Get("status"))
			assert.Equal(t, "bug", q.Get("label"))
			assert.Equal(t, "skip", q.Get("exclude_label"))
			if q.Get("q") == "refused" {
				w.WriteHeader(http.StatusForbidden)
				writeJSON(w, map[string]any{"status": 403, "error": map[string]any{"code": "scoped_operation_forbidden", "message": "global operation refused"}})
				return
			}
			if q.Get("cursor") == "next" {
				writeJSON(w, map[string]any{"mode": "lexical", "query": "history", "complete": true, "results": []any{}})
				return
			}
			writeJSON(w, map[string]any{"mode": "lexical", "query": "history", "next_cursor": "next", "complete": false, "results": []any{
				map[string]any{"issue": issueJSON(1, "spoke-project", "spk1"), "project_name": "spoke-project", "qualified_id": "spoke-project#spk1", "score": 1, "matched_in": []string{"title"}},
			}})
		default:
			assert.Contains(t, r.URL.Path, "/projects/")
			local.Add(1)
			writeJSON(w, map[string]any{"mode": "lexical", "query": "history", "complete": true, "results": []any{}})
		}
	}))
	t.Cleanup(daemon.Close)
	client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{Client: client, Scope: scope, Actor: "tester", Version: "test"})
	args := map[string]any{"query": "history", "mode": "lexical", "all": true, "status": "open", "labels": []string{"bug"}, "exclude_labels": []string{"skip"}}
	out := callWorkflowTool(t, session, "kata_search", args)
	require.Len(t, out["results"], 1)
	assert.Contains(t, string(mustJSON(t, out["results"])), "spoke-project#spk1")
	require.Equal(t, "next", out["next_cursor"])
	args["cursor"] = out["next_cursor"]
	out = callWorkflowTool(t, session, "kata_search", args)
	assert.Equal(t, true, out["complete"])
	delete(args, "cursor")
	args["query"] = "refused"
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_search", Arguments: args})
	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, "global operation refused")
	assert.Zero(t, local.Load())

	for _, mode := range []string{"auto", "lexical"} {
		args := map[string]any{"query": "history", "mode": mode}
		callWorkflowTool(t, session, "kata_search", args)
		args["cursor"] = "next"
		callToolError(t, session, "kata_search", args)
	}
	assert.EqualValues(t, 4, local.Load())
	assert.EqualValues(t, 3, global.Load())

	assert.Positive(t, catalog.Load(), "allowlist must resolve projects")
	catalogBefore := catalog.Load()
	allSession := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "tester", Version: "test"})
	allArgs := map[string]any{"query": "catalog", "mode": "lexical", "all": true}
	out = callWorkflowTool(t, allSession, "kata_search", allArgs)
	assert.Len(t, out["results"], 1)
	if results, ok := out["results"].([]any); assert.True(t, ok) {
		for _, result := range results {
			if hit, ok := result.(map[string]any); assert.True(t, ok) {
				assert.NotContains(t, hit, "deleted_at")
				assert.Equal(t, "new-project", hit["project_name"])
				assert.Equal(t, "01HAAAAAAAAAAAAAAAAAAAAAAA", hit["project_uid"])
			}
		}
	}
	assert.Equal(t, true, out["complete"])
	assert.NotContains(t, out, "project")
	assert.NotContains(t, out, "projects")
	allArgs["include_deleted"] = true
	out = callWorkflowTool(t, allSession, "kata_search", allArgs)
	assert.Len(t, out["results"], 2)
	foundDeleted := false
	if results, ok := out["results"].([]any); assert.True(t, ok) {
		for _, result := range results {
			if hit, ok := result.(map[string]any); assert.True(t, ok) {
				issue, ok := hit["issue"].(map[string]any)
				if assert.True(t, ok) {
					if issue["qualified_ref"] == "new-project#del1" {
						foundDeleted = true
						assert.Equal(t, "2026-08-12T00:00:00Z", hit["deleted_at"])
					} else {
						assert.NotContains(t, hit, "deleted_at")
						assert.Equal(t, "new-project", hit["project_name"])
						assert.Equal(t, "01HAAAAAAAAAAAAAAAAAAAAAAA", hit["project_uid"])
					}
				}
			}
		}
	}
	assert.True(t, foundDeleted, "deleted hit must be returned")
	assert.Equal(t, catalogBefore, catalog.Load(), "unrestricted global search must not request the project catalog")
	assert.EqualValues(t, 5, global.Load())

	missingScope, err := NewAllowlistScope([]ProjectIdentity{{ID: 3, UID: "01HCCCCCCCCCCCCCCCCCCCCCCC", Name: "missing-project"}})
	require.NoError(t, err)
	limited := connectTestServerWithOptions(t, Options{Client: client, Scope: missingScope, Actor: "tester", Version: "test"})
	callToolError(t, limited, "kata_search", allArgs)
	assert.EqualValues(t, 5, global.Load())
}

func TestMCPSearchAllValidation(t *testing.T) {
	session, requests := connectMultiProjectServer(t, nil)
	check := func(server *sdkmcp.ClientSession, args map[string]any, want string) {
		t.Helper()
		result, err := server.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_search", Arguments: args})
		require.NoError(t, err)
		require.True(t, result.IsError)
		assert.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, want)
	}
	args := map[string]any{"query": "work", "all": true}
	check(session, args, "all requires mode=lexical")
	for _, mode := range []string{"auto", "semantic", "hybrid"} {
		args["mode"] = mode
		check(session, args, "all requires mode=lexical")
	}
	args["mode"] = "lexical"
	args["project"] = "hub-project"
	check(session, args, "all and project are mutually exclusive")
	delete(args, "project")
	check(connectTestServer(t), args, "all requires all or allowlist project scope")
	check(session, args, "all-projects search requires daemon API 0.157.0 or newer")
	assert.Empty(t, *requests)
}

func TestMCPSearchAllRejectsOlderDaemon(t *testing.T) {
	var searches atomic.Int32
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/health" {
			writeJSON(w, map[string]any{"ok": true, "api_schema_version": "0.156.0"})
			return
		}
		searches.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(daemon.Close)
	client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "tester", Version: "test"})
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_search", Arguments: map[string]any{"query": "work", "all": true, "mode": "lexical"}})
	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, "all-projects search requires daemon API 0.157.0 or newer")
	assert.Zero(t, searches.Load())
}

func TestMCPSearchAllBlankFilters(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			writeJSON(w, map[string]any{"ok": true, "api_schema_version": "0.157.0"})
		case "/api/v1/search":
			if r.URL.Query().Get("cursor") == " " {
				http.Error(w, "invalid cursor", http.StatusBadRequest)
				return
			}
			writeJSON(w, map[string]any{"mode": "lexical", "complete": true, "results": []any{}})
		default:
			_, _ = w.Write(daemonResponse(r))
		}
	}))
	t.Cleanup(daemon.Close)
	client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "tester", Version: "test"})
	for key, value := range map[string]any{"labels": []string{" "}, "exclude_labels": []string{" "}, "cursor": " "} {
		t.Run(key, func(t *testing.T) {
			callToolError(t, session, "kata_search", map[string]any{"query": "work", "mode": "lexical", "all": true, key: value})
		})
	}
}

func TestMCPSearchProjectDeletedAt(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/search") {
			deleted := issueJSON(1, "spoke-project", "del1")
			deleted["deleted_at"] = "2026-08-12T00:00:00Z"
			writeJSON(w, map[string]any{"mode": "lexical", "complete": true, "results": []any{map[string]any{"issue": deleted, "score": 1, "matched_in": []string{"title"}}}})
			return
		}
		_, _ = w.Write(daemonResponse(r))
	}))
	t.Cleanup(daemon.Close)
	client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
	require.NoError(t, err)
	out := callWorkflowTool(t, connectTestServerWithClient(t, client), "kata_search", map[string]any{"query": "work", "include_deleted": true})
	require.Len(t, out["results"], 1)
	assert.Equal(t, "2026-08-12T00:00:00Z", out["results"].([]any)[0].(map[string]any)["deleted_at"])
}
