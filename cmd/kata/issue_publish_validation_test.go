package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/linearsync"
	"go.kenn.io/kata/internal/notionsync"
	"go.kenn.io/kata/internal/testenv"
)

type publicationValidationTransport func(*http.Request) (*http.Response, error)

func (f publicationValidationTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// Known validation reasons survive the HTTP and CLI layers; upstream diagnostics do not.
func TestIssuePublishActionableValidation(t *testing.T) {
	const source = "11111111-1111-4111-8111-111111111111"
	const database = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const workspace = "22222222-2222-4222-8222-222222222222"
	const secret = "private-diagnostic-token-and-payload"
	for _, tc := range []struct{ name, provider, code, message, hint string }{
		{"notion-open-target", "notion", "publication_open_target_required", "Choose an open Notion status.", "--todo-group"},
		{"linear-http", "linear", "publication_preflight_failed", "publication preflight failed", "Check the binding"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := publicationValidationTransport(func(r *http.Request) (*http.Response, error) {
				status := http.StatusOK
				var body any
				if tc.provider == "linear" {
					status = http.StatusForbidden
					body = map[string]any{"message": secret, "code": "publication_open_target_required"}
				} else {
					switch r.URL.Path {
					case "/v1/data_sources/" + source:
						body = map[string]any{"object": "data_source", "id": source, "parent": map[string]any{"type": "database_id", "database_id": database}, "properties": map[string]any{
							"Title":    map[string]any{"id": "title", "type": "title", "title": map[string]any{}},
							"Status":   map[string]any{"id": "status", "type": "status", "status": map[string]any{"options": []any{map[string]any{"id": "ready", "name": "Ready"}, map[string]any{"id": "done", "name": "Done"}}, "groups": []any{map[string]any{"id": "todo", "name": "To-do", "option_ids": []string{"ready"}}, map[string]any{"id": "complete", "name": "Complete", "option_ids": []string{"done"}}}}},
							"Assignee": map[string]any{"id": "people", "type": "people", "people": map[string]any{}},
						}}
					case "/v1/databases/" + database:
						body = map[string]any{"object": "database", "id": database, "data_sources": []any{map[string]any{"id": source, "name": "Example tasks"}}}
					default:
						t.Errorf("unexpected Notion request %s", r.URL.Path)
					}
				}
				raw, err := json.Marshal(body)
				if err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
			})
			lookup := func(string) (string, bool) { return secret, true }
			env := testenv.New(t, func(c *daemon.ServerConfig) {
				c.LinearSyncFetcher = linearsync.NewClient(linearsync.ClientConfig{LookupEnv: lookup, Transport: transport})
				c.NotionSyncFetcher = notionsync.NewClient(notionsync.ClientConfig{LookupEnv: lookup, Transport: transport})
			})
			dir := initBoundWorkspace(t, env.URL, "https://daemon.example/spoke-project.git")
			project, err := env.DB.ProjectByName(t.Context(), "spoke-project")
			require.NoError(t, err)
			issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Native issue", Author: "worker"})
			require.NoError(t, err)
			binding := db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: tc.provider, DisplayName: "Example source", IntervalSeconds: 300}
			if tc.provider == "linear" {
				c := linearsync.Config{WorkspaceID: workspace, TeamID: source}
				binding.SourceKey, binding.RemoteID = c.SourceKey(), c.RemoteID()
				binding.Config, err = linearsync.EncodeConfig(c)
			} else {
				binding.SourceKey, binding.RemoteID = "notion:"+source, source
				binding.Config, err = notionsync.EncodeConfig(notionsync.Config{DataSourceID: source, DatabaseID: database, TitlePropertyID: "title", StatusPropertyID: "status", AssigneePropertyID: "people", DoneStatusIDs: []string{"done"}})
			}
			require.NoError(t, err)
			_, err = env.DB.UpsertIssueSyncBinding(t.Context(), binding)
			require.NoError(t, err)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/issue-sync/%s/publish", env.URL, project.ID, tc.provider), strings.NewReader(fmt.Sprintf(`{"issue_ref":%q,"actor":"worker"}`, issue.ShortID)))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err := env.HTTP.Do(req)
			require.NoError(t, err)
			raw, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Contains(t, string(raw), tc.code)
			require.Contains(t, string(raw), tc.message)
			require.Contains(t, string(raw), tc.hint)
			require.NotContains(t, string(raw), secret)
			if tc.provider == "notion" {
				require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			}
			_, _, err = runCLIWithErr(t, env, dir, "sync", tc.provider, "publish", issue.ShortID)
			cli, ok := errors.AsType[*cliError](err)
			require.True(t, ok, "%v", err)
			require.Equal(t, tc.code, cli.Code)
			require.Equal(t, tc.message, cli.Message)
			require.Contains(t, cli.Hint, tc.hint)
			for _, mode := range []outputMode{outputHuman, outputJSON, outputAgent} {
				var rendered bytes.Buffer
				emitErrorForMode(&rendered, err, mode, true)
				require.Contains(t, rendered.String(), tc.message)
				require.Contains(t, rendered.String(), tc.hint)
				require.NotContains(t, rendered.String(), secret)
			}
			pending, pendingErr := env.DB.PendingIssuePublication(t.Context(), project.ID)
			require.NoError(t, pendingErr)
			require.Nil(t, pending)
		})
	}
}
