package mcpserver

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestBriefReadingListShapes(t *testing.T) {
	for _, key := range []string{"context.paths", "context.urls"} {
		for _, value := range []any{"text", []any{"ok", 3}, []any{"ok", nil}, map[string]any{}} {
			t.Run(fmt.Sprint(key, value), func(t *testing.T) {
				client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v1/projects":
						writeJSON(w, map[string]any{"projects": []any{projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "example-project")}})
					default:
						writeJSON(w, map[string]any{"issue": map[string]any{"uid": "source", "project_id": 1, "metadata": map[string]any{key: value}}})
					}
				})
				scope, err := NewAllowlistScope([]ProjectIdentity{{ID: 1, UID: "01HAAAAAAAAAAAAAAAAAAAAAAA", Name: "example-project"}})
				require.NoError(t, err)
				h := toolHandlers{options: Options{Client: client, Scope: scope, Actor: "worker"}}
				_, _, err = h.brief(t.Context(), nil, BriefInput{Ref: "example-project#aaaa"})
				require.ErrorContains(t, err, key)
			})
		}
	}
	for _, value := range []any{nil, []any{}, []any{"one", "two"}} {
		got, err := briefStrings("context.paths", value)
		require.NoError(t, err)
		if value != nil && len(value.([]any)) > 0 {
			require.Equal(t, []string{"one", "two"}, got)
		} else {
			require.Empty(t, got)
		}
	}
}

func TestBriefOutputSchemaDescribesContext(t *testing.T) {
	schema := schemaFor[BriefOutput]()
	for _, key := range []string{"project", "issue", "context"} {
		require.NotEmpty(t, schema.Properties[key].Properties, key)
	}
	for _, key := range []string{"issues", "findings", "paths", "urls", "guidance"} {
		require.Contains(t, schema.Properties["context"].Properties, key)
	}
}

func TestBriefRespectsScopeAndLinkDirection(t *testing.T) {
	store, wrapped, session, source, target, excluded, issue := mcpFixedScopeFixture(t)
	var peerUIDs []string
	link := func(project db.Project, title, kind string, incoming bool) {
		t.Helper()
		peer, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: title, Body: title + " body", Author: "worker"})
		require.NoError(t, err)
		peerUIDs = append(peerUIDs, peer.UID)
		from, to := issue.ID, peer.ID
		if incoming {
			from, to = to, from
		}
		_, err = store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: from, ToIssueID: to, Type: kind, Author: "worker"})
		require.NoError(t, err)
	}
	link(target, "parent spec", "parent", false)
	link(source, "blocking task", "blocks", true)
	link(source, "downstream", "blocks", false)
	link(excluded, "outside", "related", false)
	args := map[string]any{"ref": source.Name + "#" + issue.ShortID}
	packet := callWorkflowTool(t, session, "kata_brief", args)
	wrapped.requestsMu.Lock()
	requests := append([]string(nil), wrapped.requests...)
	wrapped.requestsMu.Unlock()
	for _, uid := range peerUIDs[:3] {
		count := 0
		for _, request := range requests {
			if strings.Contains(request, uid) {
				count++
			}
		}
		require.Equal(t, 1, count, "peer should be resolved once: %s; requests: %v", uid, requests)
	}
	details := packet["context"].(map[string]any)
	require.Len(t, details["issues"], 2)
	raw := string(mustJSON(t, details))
	require.Contains(t, raw, "parent spec body")
	require.Contains(t, raw, "blocking task")
	require.NotContains(t, raw, "blocking task body")
	require.NotContains(t, raw, "downstream")
	require.NotContains(t, string(mustJSON(t, packet)), "outside")
	require.Contains(t, details["guidance"], "kata_close")
	delete(packet, "context")
	require.Equal(t, callWorkflowTool(t, session, "kata_show", args), packet)
}

func TestBriefDoesNotTreatRedactedReplyAsRoot(t *testing.T) {
	const allowed = "01HAAAAAAAAAAAAAAAAAAAAAAA"
	const excluded = "01HBBBBBBBBBBBBBBBBBBBBBBB"
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects":
			writeJSON(w, map[string]any{"projects": []any{projectJSON(1, allowed, "example-project")}})
		case "/api/v1/projects/1/issues/aaaa":
			writeJSON(w, map[string]any{"issue": map[string]any{"uid": "source", "project_id": 1}, "comments": []any{map[string]any{"uid": "reply", "author": "worker", "body": "Answer", "created_at": "2030-01-01T00:00:00Z", "reply": map[string]any{"uid": "target", "kind": "reply", "project_uid": excluded}}}})
		default:
			http.NotFound(w, r)
		}
	})
	scope, err := NewAllowlistScope([]ProjectIdentity{{ID: 1, UID: allowed, Name: "example-project"}})
	require.NoError(t, err)
	h := toolHandlers{options: Options{Client: client, Scope: scope, Actor: "worker"}}
	_, out, err := h.brief(t.Context(), nil, BriefInput{Ref: "example-project#aaaa"})
	require.NoError(t, err)
	require.Nil(t, out.Issue.Comments[0].Reply)
	require.Empty(t, out.Context.Findings)
}

func TestBriefWarnsWhenFindingsMayBeIncomplete(t *testing.T) {
	store, _, session, source, _, _, issue := mcpFixedScopeFixture(t)
	older, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Older finding"})
	require.NoError(t, err)
	newer, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Newer finding"})
	require.NoError(t, err)
	args := map[string]any{"ref": source.Name + "#" + issue.ShortID, "comment_limit": 1}
	packet := callWorkflowTool(t, session, "kata_brief", args)
	require.Equal(t, true, packet["comments_truncated"])
	context := packet["context"].(map[string]any)
	require.Equal(t, []any{newer.UID}, context["findings"])
	require.NotContains(t, context["findings"], older.UID)
	require.Contains(t, context["guidance"], "findings may be incomplete")
	args["comment_limit"] = 2
	packet = callWorkflowTool(t, session, "kata_brief", args)
	require.Equal(t, false, packet["comments_truncated"])
	require.NotContains(t, packet["context"].(map[string]any)["guidance"], "findings may be incomplete")
}
