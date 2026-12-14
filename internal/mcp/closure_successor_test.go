package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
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
	var output map[string]any
	require.NoError(t, json.Unmarshal(mustJSON(t, result.StructuredContent), &output))
	if call.name == "kata_show" {
		return output["issue"].(map[string]any)
	}
	key := "issues"
	if call.name == "kata_search" {
		key = "results"
	}
	for _, row := range output[key].([]any) {
		candidate := row.(map[string]any)
		if call.name == "kata_search" {
			candidate = candidate["issue"].(map[string]any)
		}
		if candidate["uid"] == uid {
			return candidate
		}
	}
	t.Fatalf("%s did not return issue %s", call.name, uid)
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
		case "/api/v1/issues":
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
	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{"kata_show", map[string]any{"ref": "hub-project#hbb1"}},
		{"kata_list", map[string]any{}},
		{"kata_search", map[string]any{"query": "parcel", "mode": "lexical"}},
	} {
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: call.name, Arguments: call.args})
		require.NoError(t, err)
		require.False(t, result.IsError, "%s", mustJSON(t, result))
		out := result.StructuredContent.(map[string]any)
		var issue map[string]any
		switch call.name {
		case "kata_show":
			issue = out["issue"].(map[string]any)
		case "kata_list":
			issue = out["issues"].([]any)[0].(map[string]any)
		case "kata_search":
			issue = out["results"].([]any)[0].(map[string]any)["issue"].(map[string]any)
		}
		require.Equal(t, "superseded", issue["closed_reason"], call.name)
		require.NotContains(t, issue, "successor", call.name)
	}
}

// A successor follows its current project, not the daemon credential's wider access.
func TestMCPClosureSuccessorFixedScope(t *testing.T) {
	store, _, _, source, target, excluded, old := mcpFixedScopeFixture(t)
	// Model a daemon that returns credential-visible successors without enforcing
	// the newer project-scope request header.
	d := daemon.NewServer(daemon.ServerConfig{DB: store})
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del("X-Kata-Project-Scope")
		d.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(httpServer.Close)
	client, err := kataclient.NewWithHTTPClient(httpServer.URL, httpServer.Client())
	require.NoError(t, err)
	allow, err := NewAllowlistScope([]ProjectIdentity{{ID: source.ID, UID: source.UID, Name: source.Name}, {ID: target.ID, UID: target.UID, Name: target.Name}})
	require.NoError(t, err)
	allowSession := connectTestServerWithOptions(t, Options{Client: client, Scope: allow, Actor: "worker", Version: "test"})
	replacement, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: target.ID, Title: "replacement", Author: "worker"})
	require.NoError(t, err)
	_, _, _, err = store.CloseIssueWithEvents(t.Context(), old.ID, "superseded", "worker", "Replaced by the newer issue.", []db.Evidence{{Type: "superseded-by", IssueRef: replacement.UID}})
	require.NoError(t, err)
	bound, err := NewBoundScope(ProjectIdentity{ID: source.ID, UID: source.UID, Name: source.Name})
	require.NoError(t, err)
	boundSession := connectTestServerWithOptions(t, Options{Client: client, Scope: bound, Actor: "worker", Version: "test"})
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
