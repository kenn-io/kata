package mcpserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMCPCommentFindingFields(t *testing.T) {
	for _, tc := range []struct {
		name     string
		version  string
		severity string
		wantErr  string
	}{
		{name: "current daemon", version: "0.147.0", severity: "blocker"},
		{name: "older daemon", version: "0.134.0", severity: "blocker", wantErr: "review findings requires daemon API 0.147.0"},
		{name: "older daemon, scope and key only", version: "0.134.0", wantErr: "review findings requires daemon API 0.147.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent map[string]any
			client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/health":
					writeJSON(w, map[string]any{"api_schema_version": tc.version})
				case "/api/v1/projects":
					writeJSON(w, map[string]any{"projects": []any{projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "example-project")}})
				case "/api/v1/projects/1/issues/aaaa/comments":
					require.NoError(t, json.NewDecoder(r.Body).Decode(&sent))
					writeJSON(w, map[string]any{"issue": map[string]any{"uid": "issue"}, "comment": map[string]any{"uid": "comment", "body": "Finding", "finding_severity": "blocker", "finding_scope": "a.go:L3", "finding_key": "r1-1"}, "changed": false})
				default:
					http.NotFound(w, r)
				}
			})
			scope, err := NewAllowlistScope([]ProjectIdentity{{ID: 1, UID: "01HAAAAAAAAAAAAAAAAAAAAAAA", Name: "example-project"}})
			require.NoError(t, err)
			h := toolHandlers{options: Options{Client: client, Scope: scope, Actor: "worker"}}
			_, out, err := h.comment(t.Context(), nil, CommentInput{Ref: "example-project#aaaa", Body: "Finding", IdempotencyKey: "finding-key", FindingSeverity: tc.severity, FindingScope: "a.go:L3", FindingKey: "r1-1"})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, sent, "an older daemon must not receive the request")
				return
			}
			require.NoError(t, err)
			require.Equal(t, "blocker", sent["finding_severity"])
			require.Equal(t, "a.go:L3", sent["finding_scope"])
			require.Equal(t, "r1-1", sent["finding_key"])
			require.Equal(t, "blocker", out.Comment.FindingSeverity)
			require.Equal(t, "r1-1", out.Comment.FindingKey)
			require.False(t, out.Changed)
		})
	}
}

func TestMCPShowFindingsAndCloseWarning(t *testing.T) {
	var findingsQuery string
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			writeJSON(w, map[string]any{"api_schema_version": "0.147.0"})
		case "/api/v1/projects":
			writeJSON(w, map[string]any{"projects": []any{projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "example-project")}})
		case "/api/v1/projects/1/issues/aaaa":
			findingsQuery = r.URL.Query().Get("findings")
			comments := []any{}
			for i, severity := range []string{"blocker", "major", "nit"} {
				comments = append(comments, map[string]any{"issue_uid": "issue", "uid": "01AAAAAAAAAAAAAAAAAAAAAAA" + string(rune('A'+i)), "author": "reviewer", "body": severity, "created_at": "2030-01-01T00:00:00Z", "finding_severity": severity, "finding_status": "open"})
			}
			writeJSON(w, map[string]any{"issue": map[string]any{"project_id": 1, "uid": "issue", "short_id": "aaaa"}, "comments": comments})
		case "/api/v1/projects/1/issues/aaaa/actions/close":
			writeJSON(w, map[string]any{"issue": map[string]any{"project_id": 1, "project_uid": "01HAAAAAAAAAAAAAAAAAAAAAAA", "uid": "issue", "short_id": "aaaa", "status": "closed"}, "event": map[string]any{"id": 1}, "changed": true, "open_blocker_findings": []string{"c:aaaaaa"}})
		default:
			http.NotFound(w, r)
		}
	})
	scope, err := NewAllowlistScope([]ProjectIdentity{{ID: 1, UID: "01HAAAAAAAAAAAAAAAAAAAAAAA", Name: "example-project"}})
	require.NoError(t, err)
	h := toolHandlers{options: Options{Client: client, Scope: scope, Actor: "worker"}}
	_, shown, err := h.show(t.Context(), nil, ShowInput{Ref: "example-project#aaaa", Findings: "open", CommentLimit: 2})
	require.NoError(t, err)
	require.Equal(t, "open", findingsQuery)
	require.Len(t, shown.Issue.Comments, 2)
	require.Equal(t, "blocker", shown.Issue.Comments[0].FindingSeverity, "the comment limit keeps the most severe findings")
	require.Equal(t, "open", shown.Issue.Comments[0].FindingStatus)

	_, closed, err := h.close(t.Context(), nil, CloseInput{Ref: "example-project#aaaa", Reason: "done", Message: "Implemented the example behavior and ran the focused tests.", Evidence: []Evidence{{Type: "test", Command: "go test ./internal/example"}}})
	require.NoError(t, err)
	require.Equal(t, []string{"c:aaaaaa"}, closed.OpenBlockerFindings)
}

func TestMCPCloseWarningOutputSchema(t *testing.T) {
	options := defaultCatalogOptions(inertTestClient(t))
	options.Events = true
	session := connectTestServerWithOptions(t, options)
	result, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	foundClose := false
	for _, tool := range result.Tools {
		properties := schemaObject(t, tool.OutputSchema)["properties"].(map[string]any)
		if tool.Name == "kata_close" {
			foundClose = true
			require.Contains(t, properties, "open_blocker_findings")
		} else {
			require.NotContains(t, properties, "open_blocker_findings", tool.Name)
		}
	}
	require.True(t, foundClose)
}

func TestMCPAcceptRiskRequiresFindingsAPI(t *testing.T) {
	var sent bool
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			writeJSON(w, map[string]any{"api_schema_version": "0.134.0"})
		case "/api/v1/projects":
			writeJSON(w, map[string]any{"projects": []any{projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "example-project")}})
		default:
			sent = true
			http.NotFound(w, r)
		}
	})
	scope, err := NewAllowlistScope([]ProjectIdentity{{ID: 1, UID: "01HAAAAAAAAAAAAAAAAAAAAAAA", Name: "example-project"}})
	require.NoError(t, err)
	h := toolHandlers{options: Options{Client: client, Scope: scope, Actor: "worker"}}
	_, _, err = h.comment(t.Context(), nil, CommentInput{Ref: "example-project#aaaa", Body: "Only the retired importer reaches this path; we keep the risk.", IdempotencyKey: "accept-key", ReplyTo: "c:aaaaaa", Kind: "accept_risk"})
	require.ErrorContains(t, err, "review findings requires daemon API 0.147.0")
	require.False(t, sent, "an older daemon must not receive the request")
}

func TestMCPShowFindingsPaging(t *testing.T) {
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			writeJSON(w, map[string]any{"api_schema_version": "0.147.0"})
		case "/api/v1/projects":
			writeJSON(w, map[string]any{"projects": []any{projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "example-project")}})
		case "/api/v1/projects/1/issues/aaaa":
			comments := make([]any, 105)
			for i := range comments {
				comments[i] = map[string]any{"issue_uid": "issue", "uid": fmt.Sprintf("01%024d", i), "author": "reviewer", "body": fmt.Sprint(i), "created_at": "2030-01-01T00:00:00Z", "finding_severity": "major", "finding_status": "open"}
			}
			writeJSON(w, map[string]any{"issue": map[string]any{"project_id": 1, "uid": "issue", "short_id": "aaaa"}, "comments": comments})
		default:
			http.NotFound(w, r)
		}
	})
	scope, err := NewAllowlistScope([]ProjectIdentity{{ID: 1, UID: "01HAAAAAAAAAAAAAAAAAAAAAAA", Name: "example-project"}})
	require.NoError(t, err)
	h := toolHandlers{options: Options{Client: client, Scope: scope, Actor: "worker"}}
	for _, tc := range []struct {
		offset, count int
		truncated     bool
	}{{0, 100, true}, {100, 5, false}, {105, 0, false}, {1000, 0, false}} {
		_, out, err := h.show(t.Context(), nil, ShowInput{Ref: "example-project#aaaa", Findings: "all", CommentLimit: 100, FindingsOffset: &tc.offset})
		require.NoError(t, err)
		require.Len(t, out.Issue.Comments, tc.count)
		require.Equal(t, tc.truncated, out.CommentsTruncated)
		if tc.count > 0 {
			require.Equal(t, fmt.Sprint(tc.offset), out.Issue.Comments[0].Body)
		}
	}
	negative := -1
	_, _, err = h.show(t.Context(), nil, ShowInput{Ref: "example-project#aaaa", Findings: "all", FindingsOffset: &negative})
	require.Error(t, err)
	zero := 0
	_, _, err = h.show(t.Context(), nil, ShowInput{Ref: "example-project#aaaa", FindingsOffset: &zero})
	require.Error(t, err)
}
