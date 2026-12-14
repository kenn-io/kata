package mcpserver

import (
	"encoding/json"
	"net/http"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestMCPClosureSuccessors(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	replacement, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Replacement", Author: "agent"})
	require.NoError(t, err)
	client, err := kataclient.NewWithHTTPClient(env.URL, env.HTTP)
	require.NoError(t, err)
	bound, err := NewBoundScope(ProjectIdentity{ID: project.ID, UID: project.UID, Name: project.Name})
	require.NoError(t, err)
	for _, reason := range []string{"duplicate", "superseded"} {
		t.Run(reason, func(t *testing.T) {
			old, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Parcel " + reason, Author: "agent"})
			require.NoError(t, err)
			_, _, changed, err := env.DB.CloseIssueWithEvents(ctx, old.ID, reason, "agent", "Replaced by the newer issue.", []db.Evidence{{Type: map[string]string{"duplicate": "duplicate-of", "superseded": "superseded-by"}[reason], IssueRef: replacement.UID}})
			require.NoError(t, err)
			require.True(t, changed)
			check := func(session *sdkmcp.ClientSession, closed bool) {
				t.Helper()
				for _, call := range closureReadCalls(project.Name, old.ShortID, old.Title) {
					issue := closureReadIssue(t, session, call, old.UID)
					if closed {
						require.Equal(t, reason, issue["closed_reason"], call.name)
						successor := issue["successor"].(map[string]any)
						require.Equal(t, project.Name+"#"+replacement.ShortID, successor["qualified_id"], call.name)
					} else {
						require.NotContains(t, issue, "closed_reason", call.name)
						require.NotContains(t, issue, "successor", call.name)
					}
				}
			}
			for name, scope := range map[string]*Scope{"bound": bound, "all": NewAllScope()} {
				t.Run(name, func(t *testing.T) {
					session := connectTestServerWithOptions(t, Options{Client: client, Scope: scope, Actor: "agent", Version: "test"})
					check(session, true)
				})
			}
			_, _, changed, err = env.DB.ReopenIssue(ctx, old.ID, "agent")
			require.NoError(t, err)
			require.True(t, changed)
			session := connectTestServerWithOptions(t, Options{Client: client, Scope: bound, Actor: "agent", Version: "test"})
			check(session, false)
		})
	}
}

type closureCall struct {
	name string
	args map[string]any
}

func closureReadCalls(project, ref, title string) []closureCall {
	return []closureCall{
		{"kata_show", map[string]any{"ref": project + "#" + ref}},
		{"kata_list", map[string]any{}},
		{"kata_list", map[string]any{"project": project}},
		{"kata_search", map[string]any{"query": title, "mode": "lexical"}},
	}
}

func closureReadIssue(t *testing.T, session *sdkmcp.ClientSession, call closureCall, uid string) map[string]any {
	t.Helper()
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: call.name, Arguments: call.args})
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", mustJSON(t, result))
	structured := closureIssueFromJSON(t, call.name, uid, mustJSON(t, result.StructuredContent))
	require.Len(t, result.Content, 1, call.name)
	content, ok := result.Content[0].(*sdkmcp.TextContent)
	require.True(t, ok, "%s: expected text content", call.name)
	textIssue := closureIssueFromJSON(t, call.name, uid, []byte(content.Text))
	for _, field := range []string{"closed_reason", "successor"} {
		want, present := structured[field]
		if present {
			require.Equal(t, want, textIssue[field], "%s: %s", call.name, field)
		} else {
			require.NotContains(t, textIssue, field, call.name)
		}
	}
	return structured
}

func closureIssueFromJSON(t *testing.T, tool, uid string, raw []byte) map[string]any {
	t.Helper()
	var output map[string]any
	require.NoError(t, json.Unmarshal(raw, &output), tool)
	if tool == "kata_show" {
		return output["issue"].(map[string]any)
	}
	key := "issues"
	if tool == "kata_search" {
		key = "results"
	}
	for _, row := range output[key].([]any) {
		candidate := row.(map[string]any)
		if tool == "kata_search" {
			candidate = candidate["issue"].(map[string]any)
		}
		if candidate["uid"] == uid {
			return candidate
		}
	}
	t.Fatalf("%s did not return issue %s", tool, uid)
	return nil
}

// The daemon can withhold a successor even while returning a closed reason.
func TestMCPWithheldClosureSuccessor(t *testing.T) {
	session, _ := connectMultiProjectServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		issue := globalIssueJSON(2, "01HBBBBBBBBBBBBBBBBBBBBBBB", "hub-project", "hbb1")
		issue["status"] = "closed"
		issue["closed_reason"] = "superseded"
		switch r.URL.Path {
		case "/api/v1/projects/2/issues/hbb1":
			writeJSON(w, map[string]any{"issue": issue, "labels": []any{}, "links": []any{}, "comments": []any{}})
		case "/api/v1/issues", "/api/v1/projects/2/issues":
			writeJSON(w, map[string]any{"issues": []any{issue}, "complete": true})
		case "/api/v1/projects/2/search":
			writeJSON(w, map[string]any{"query": "parcel", "mode": "lexical", "complete": true, "results": []any{map[string]any{"issue": issue, "score": 1, "matched_in": []string{"title"}}}})
		case "/api/v1/projects/1/search":
			writeJSON(w, map[string]any{"query": "parcel", "mode": "lexical", "complete": true, "results": []any{}})
		default:
			return false
		}
		return true
	})
	for _, call := range closureReadCalls("hub-project", "hbb1", "parcel") {
		issue := closureReadIssue(t, session, call, "01ARZ3NDEKTSV4RRFFQ69G5FAV")
		require.Equal(t, "superseded", issue["closed_reason"], call.name)
		require.NotContains(t, issue, "successor", call.name)
	}
}

// The daemon checks the successor’s current project against the MCP startup scope.
func TestMCPClosureSuccessorFixedScope(t *testing.T) {
	store, fixture, allowSession, source, target, excluded, old := mcpFixedScopeFixture(t)
	replacement, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: target.ID, Title: "replacement", Author: "worker"})
	require.NoError(t, err)
	_, _, _, err = store.CloseIssueWithEvents(t.Context(), old.ID, "superseded", "worker", "Replaced by the newer issue.", []db.Evidence{{Type: "superseded-by", IssueRef: replacement.UID}})
	require.NoError(t, err)
	bound, err := NewBoundScope(ProjectIdentity{ID: source.ID, UID: source.UID, Name: source.Name})
	require.NoError(t, err)
	boundSession := connectTestServerWithOptions(t, Options{Client: fixture.client, Scope: bound, Actor: "worker", Version: "test"})
	check := func(session *sdkmcp.ClientSession, visible bool) {
		t.Helper()
		for _, call := range closureReadCalls(source.Name, old.ShortID, old.Title) {
			issue := closureReadIssue(t, session, call, old.UID)
			require.Equal(t, "superseded", issue["closed_reason"], call.name)
			if visible {
				require.Equal(t, replacement.UID, issue["successor"].(map[string]any)["uid"], call.name)
			} else {
				require.NotContains(t, issue, "successor", call.name)
			}
		}
	}
	check(allowSession, true)
	check(boundSession, false)
	mcpMoveOutside(t, store, target, excluded, replacement)
	check(allowSession, false)
}
