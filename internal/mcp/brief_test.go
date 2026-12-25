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
				metadata := map[string]any{"context.paths": []string{"README.md"}, "context.urls": []string{"https://example.com"}}
				metadata[key] = value
				client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v1/health":
						writeJSON(w, map[string]any{"api_schema_version": "0.28.0"})
					case "/api/v1/projects":
						writeJSON(w, map[string]any{"projects": []any{projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "example-project")}})
					default:
						writeJSON(w, map[string]any{"issue": map[string]any{"uid": "source", "project_id": 1, "metadata": metadata}})
					}
				})
				scope, err := NewAllowlistScope([]ProjectIdentity{{ID: 1, UID: "01HAAAAAAAAAAAAAAAAAAAAAAA", Name: "example-project"}})
				require.NoError(t, err)
				h := toolHandlers{options: Options{Client: client, Scope: scope, Actor: "worker"}}
				_, out, err := h.brief(t.Context(), nil, BriefInput{Ref: "example-project#aaaa"})
				require.NoError(t, err)
				require.Len(t, out.Context.Warnings, 1)
				require.Contains(t, out.Context.Warnings[0], key)
				if key == "context.paths" {
					require.Equal(t, []string{"https://example.com"}, out.Context.URLs)
				} else {
					require.Len(t, out.Context.Paths, 1)
					require.Equal(t, "README.md", out.Context.Paths[0].Path)
				}
			})
		}
	}
	var out BriefOutput
	briefReadingList(&out.Context, map[string]any{"context.paths": "bad", "context.urls": "bad"})
	require.Len(t, out.Context.Warnings, 2)
	require.Contains(t, out.Context.Warnings[0], "context.paths")
	require.Contains(t, out.Context.Warnings[1], "context.urls")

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
	for _, key := range []string{"issues", "findings", "paths", "urls", "warnings", "guidance"} {
		require.Contains(t, schema.Properties["context"].Properties, key)
	}
}

func TestBriefRespectsScopeAndLinkDirection(t *testing.T) {
	store, wrapped, session, source, target, excluded, issue := mcpFixedScopeFixture(t)
	link := func(project db.Project, title, kind string, incoming bool) db.Issue {
		t.Helper()
		peer, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: title, Body: title + " body", Author: "worker"})
		require.NoError(t, err)
		from, to := issue.ID, peer.ID
		if incoming {
			from, to = to, from
		}
		_, err = store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: from, ToIssueID: to, Type: kind, Author: "worker"})
		require.NoError(t, err)
		return peer
	}
	link(target, "parent spec", "parent", false)
	link(source, "blocking task", "blocks", true)
	link(source, "downstream", "blocks", false)
	link(excluded, "outside", "related", false)
	deleted := link(source, "deleted peer", "related", false)
	_, _, _, err := store.SoftDeleteIssue(t.Context(), deleted.ID, "worker", "")
	require.NoError(t, err)
	args := map[string]any{"ref": source.Name + "#" + issue.ShortID}
	graphPath := fmt.Sprintf("GET /api/v1/projects/%d/issues/%s/graph?depth=1", source.ID, issue.UID)
	takeRequests(wrapped)
	packet := callWorkflowTool(t, session, "kata_brief", args)
	assertGraphRequests(t, takeRequests(wrapped), graphPath, 1)
	details := packet["context"].(map[string]any)
	require.Len(t, details["issues"], 2)
	raw := string(mustJSON(t, details))
	require.Contains(t, raw, "parent spec body")
	require.Contains(t, raw, "blocking task")
	require.NotContains(t, raw, "blocking task body")
	require.NotContains(t, raw, "downstream")
	packetJSON := string(mustJSON(t, packet))
	require.NotContains(t, packetJSON, "outside")
	require.NotContains(t, packetJSON, deleted.ShortID)
	require.Contains(t, details["guidance"], "kata_close")
	delete(packet, "context")
	shown := callWorkflowTool(t, session, "kata_show", args)
	assertGraphRequests(t, takeRequests(wrapped), graphPath, 1)
	require.Equal(t, shown, packet)
}

func TestBriefAllScopeUsesGraphAndMarksDeletedLinkUnavailable(t *testing.T) {
	store, wrapped, _, source, _, _, issue := mcpFixedScopeFixture(t)
	link := func(title string) db.Issue {
		t.Helper()
		peer, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: title, Author: "worker"})
		require.NoError(t, err)
		_, err = store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: issue.ID, ToIssueID: peer.ID, Type: "related", Author: "worker"})
		require.NoError(t, err)
		return peer
	}
	live := link("live peer")
	deleted := link("deleted peer")
	_, _, _, err := store.SoftDeleteIssue(t.Context(), deleted.ID, "worker", "")
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{Client: wrapped.client, Scope: NewAllScope(), Actor: "worker", Version: "test"})
	takeRequests(wrapped)

	packet := callWorkflowTool(t, session, "kata_brief", map[string]any{"ref": source.Name + "#" + issue.ShortID})
	graphPath := fmt.Sprintf("GET /api/v1/projects/%d/issues/%s/graph?depth=1", source.ID, issue.UID)
	assertGraphRequests(t, takeRequests(wrapped), graphPath, 1)

	details := packet["context"].(map[string]any)
	issues := details["issues"].([]any)
	require.Len(t, issues, 2)
	byRef := map[string]map[string]any{}
	for _, item := range issues {
		entry := item.(map[string]any)
		byRef[entry["ref"].(string)] = entry
	}
	liveEntry := byRef[source.Name+"#"+live.ShortID]
	require.Equal(t, "open", liveEntry["status"])
	require.Equal(t, "live peer", liveEntry["title"])
	deletedEntry := byRef[source.Name+"#"+deleted.ShortID]
	require.Equal(t, "unavailable", deletedEntry["status"])
	require.NotContains(t, deletedEntry, "title")
}

func TestBriefAllScopeSkipsGraphForNonBriefLinks(t *testing.T) {
	store, wrapped, _, source, _, _, issue := mcpFixedScopeFixture(t)
	child, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "child task", Author: "worker"})
	require.NoError(t, err)
	_, err = store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: child.ID, ToIssueID: issue.ID, Type: "parent", Author: "worker"})
	require.NoError(t, err)
	downstream, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "downstream task", Author: "worker"})
	require.NoError(t, err)
	_, err = store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: issue.ID, ToIssueID: downstream.ID, Type: "blocks", Author: "worker"})
	require.NoError(t, err)

	session := connectTestServerWithOptions(t, Options{Client: wrapped.client, Scope: NewAllScope(), Actor: "worker", Version: "test"})
	takeRequests(wrapped)

	packet := callWorkflowTool(t, session, "kata_brief", map[string]any{"ref": source.Name + "#" + issue.ShortID})
	graphPath := fmt.Sprintf("GET /api/v1/projects/%d/issues/%s/graph?depth=1", source.ID, issue.UID)
	assertGraphRequests(t, takeRequests(wrapped), graphPath, 0)

	issueData := packet["issue"].(map[string]any)
	require.Len(t, issueData["links"], 2)
	details := packet["context"].(map[string]any)
	require.NotContains(t, details, "issues")
}

func TestBriefAllScopeFetchesSingleLinkedTaskDirectly(t *testing.T) {
	store, wrapped, _, source, _, _, issue := mcpFixedScopeFixture(t)
	related, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "related spec", Author: "worker"})
	require.NoError(t, err)
	_, err = store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: issue.ID, ToIssueID: related.ID, Type: "related", Author: "worker"})
	require.NoError(t, err)
	for _, title := range []string{"subtask one", "subtask two"} {
		child, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: title, Author: "worker"})
		require.NoError(t, err)
		_, err = store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: child.ID, ToIssueID: issue.ID, Type: "parent", Author: "worker"})
		require.NoError(t, err)
	}

	session := connectTestServerWithOptions(t, Options{Client: wrapped.client, Scope: NewAllScope(), Actor: "worker", Version: "test"})
	takeRequests(wrapped)

	packet := callWorkflowTool(t, session, "kata_brief", map[string]any{"ref": source.Name + "#" + issue.ShortID})
	requests := takeRequests(wrapped)
	wantDirect := "GET /api/v1/issues/" + related.UID
	directCount := 0
	for _, request := range requests {
		path, _, _ := strings.Cut(request, "?")
		require.False(t, strings.HasSuffix(path, "/graph"), "single-link unrestricted brief must not call /graph; requests: %v", requests)
		if strings.Contains(request, "/api/v1/issues/") {
			require.Equal(t, wantDirect, request, "unexpected direct issue lookup; requests: %v", requests)
			directCount++
		}
	}
	require.Equal(t, 1, directCount, "expected 1 direct issue lookup; requests: %v", requests)

	issueData := packet["issue"].(map[string]any)
	require.Len(t, issueData["links"], 3)
	details := packet["context"].(map[string]any)
	issues := details["issues"].([]any)
	require.Len(t, issues, 1)
	entry := issues[0].(map[string]any)
	require.Equal(t, "related", entry["kind"])
	require.Equal(t, source.Name+"#"+related.ShortID, entry["ref"])
	require.Equal(t, "related spec", entry["title"])
	require.Equal(t, "open", entry["status"])
}

func takeRequests(wrapped *mcpMoveBeforeWriteStore) []string {
	wrapped.requestsMu.Lock()
	defer wrapped.requestsMu.Unlock()
	out := append([]string(nil), wrapped.requests...)
	wrapped.requests = nil
	return out
}

func assertGraphRequests(t *testing.T, requests []string, graphPath string, wantCount int) {
	t.Helper()
	graphCount := 0
	for _, request := range requests {
		require.NotContains(t, request, "/api/v1/issues/", "must not fetch linked tasks one by one; requests: %v", requests)
		path, _, _ := strings.Cut(request, "?")
		if request == graphPath || strings.HasSuffix(path, "/graph") {
			require.Equal(t, graphPath, request, "unexpected graph request; requests: %v", requests)
			graphCount++
		}
	}
	require.Equal(t, wantCount, graphCount, "unexpected graph request count; requests: %v", requests)
}

func TestBriefDoesNotTreatRedactedReplyAsRoot(t *testing.T) {
	const allowed = "01HAAAAAAAAAAAAAAAAAAAAAAA"
	const excluded = "01HBBBBBBBBBBBBBBBBBBBBBBB"
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			writeJSON(w, map[string]any{"api_schema_version": "0.28.0"})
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

func TestBriefCommentPagination(t *testing.T) {
	const allowed = "01HAAAAAAAAAAAAAAAAAAAAAAA"
	const excluded = "01HBBBBBBBBBBBBBBBBBBBBBBB"
	comments := []any{map[string]any{"uid": "root", "author": "finder", "body": "finding", "created_at": "2030-01-01T00:00:00Z"}}
	for i := range 22 {
		comments = append(comments, map[string]any{"uid": fmt.Sprintf("reply-%02d", i), "author": "worker", "body": "answer", "created_at": "2030-01-02T00:00:00Z", "reply": map[string]any{"uid": "hidden", "kind": "reply", "project_uid": excluded}})
	}
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			writeJSON(w, map[string]any{"api_schema_version": "0.28.0"})
		case "/api/v1/projects":
			writeJSON(w, map[string]any{"projects": []any{projectJSON(1, allowed, "example-project")}})
		case "/api/v1/projects/1/issues/aaaa":
			writeJSON(w, map[string]any{"issue": map[string]any{"uid": "source", "project_id": 1}, "comments": comments})
		default:
			http.NotFound(w, r)
		}
	})
	scope, err := NewAllowlistScope([]ProjectIdentity{{ID: 1, UID: allowed, Name: "example-project"}})
	require.NoError(t, err)
	h := toolHandlers{options: Options{Client: client, Scope: scope, Actor: "worker"}}
	input := BriefInput{Ref: "example-project#aaaa"}
	_, first, err := h.brief(t.Context(), nil, input)
	require.NoError(t, err)
	require.Len(t, first.Issue.Comments, 20)
	require.Empty(t, first.Context.Findings)
	require.Equal(t, 20, *first.NextCommentOffset)
	require.True(t, first.CommentsTruncated)
	for _, c := range first.Issue.Comments {
		require.Nil(t, c.Reply)
	}
	input.CommentOffset = *first.NextCommentOffset
	_, last, err := h.brief(t.Context(), nil, input)
	require.NoError(t, err)
	require.Len(t, last.Issue.Comments, 3)
	require.Equal(t, []string{"root"}, last.Context.Findings)
	require.Nil(t, last.NextCommentOffset)
	require.True(t, last.CommentsTruncated)
	require.NotEqual(t, last.Issue.Comments[2].UID, first.Issue.Comments[0].UID)
	input.CommentOffset = 3
	_, exact, err := h.brief(t.Context(), nil, input)
	require.NoError(t, err)
	require.Len(t, exact.Issue.Comments, 20)
	require.Nil(t, exact.NextCommentOffset)
	input.CommentOffset = 23
	_, empty, err := h.brief(t.Context(), nil, input)
	require.NoError(t, err)
	require.Empty(t, empty.Issue.Comments)
	require.Nil(t, empty.NextCommentOffset)
	input.CommentOffset = 999999
	_, empty, err = h.brief(t.Context(), nil, input)
	require.NoError(t, err)
	require.Empty(t, empty.Issue.Comments)
	input.CommentOffset = -1
	_, _, err = h.brief(t.Context(), nil, input)
	require.ErrorContains(t, err, "comment_offset")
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
