package synccmd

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

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/linearsync"
	"go.kenn.io/kata/internal/testenv"
)

type publicationValidationTransport func(*http.Request) (*http.Response, error)

func (f publicationValidationTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// Known validation reasons survive the HTTP and CLI layers; upstream diagnostics do not.
func TestIssuePublishActionableValidation(t *testing.T) {
	const source = "11111111-1111-4111-8111-111111111111"
	const workspace = "22222222-2222-4222-8222-222222222222"
	const secret = "private-diagnostic-token-and-payload"
	known := false
	transport := publicationValidationTransport(func(r *http.Request) (*http.Response, error) {
		if known {
			var req struct {
				Query string `json:"query"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				return nil, err
			}
			var data any
			if strings.Contains(req.Query, "KataLinearScope") {
				data = map[string]any{"viewer": map[string]any{"organization": map[string]any{"id": workspace}}, "team": map[string]any{"id": source, "name": "Example", "organization": map[string]any{"id": workspace}}}
			} else {
				data = map[string]any{"workflowStates": map[string]any{"nodes": []any{map[string]any{"id": "33333333-3333-4333-8333-333333333333", "type": "completed", "position": 0, "team": map[string]any{"id": source}}}, "pageInfo": map[string]any{"hasNextPage": false}}}
			}
			raw, err := json.Marshal(map[string]any{"data": data})
			if err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
		}
		status := http.StatusForbidden
		body := map[string]any{"message": secret, "code": "publication_open_target_required"}
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})
	lookup := func(string) (string, bool) { return secret, true }
	env := testenv.New(t, func(c *httpd.Config) {
		c.LinearSyncFetcher = linearsync.NewClient(linearsync.ClientConfig{LookupEnv: lookup, Transport: transport})
	})
	dir := clitest.InitBoundWorkspace(t, env.URL, "https://daemon.example/spoke-project.git")
	project, err := env.DB.ProjectByName(t.Context(), "spoke-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Native issue", Author: "worker"})
	require.NoError(t, err)
	binding := db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "linear", DisplayName: "Example source", IntervalSeconds: 300}
	c := linearsync.Config{WorkspaceID: workspace, TeamID: source}
	binding.SourceKey, binding.RemoteID = c.SourceKey(), c.RemoteID()
	binding.Config, err = linearsync.EncodeConfig(c)
	require.NoError(t, err)
	_, err = env.DB.UpsertIssueSyncBinding(t.Context(), binding)
	require.NoError(t, err)
	_, _, err = realdaemon.RunCLIWithErr(t, env, dir, "sync", "linear", "publish", issue.ShortID)
	cliErr, ok := errors.AsType[*cli.Error](err)
	require.True(t, ok, "%v", err)
	require.Equal(t, "publication_preflight_failed", cliErr.Code)
	require.Equal(t, "publication preflight failed", cliErr.Message)
	require.Contains(t, cliErr.Hint, "Check the binding")
	require.NotContains(t, fmt.Sprintf("%+v", cliErr), secret)
	known = true
	_, _, err = realdaemon.RunCLIWithErr(t, env, dir, "sync", "linear", "publish", issue.ShortID)
	cliErr, ok = errors.AsType[*cli.Error](err)
	require.True(t, ok, "%v", err)
	require.Equal(t, "publication_open_target_required", cliErr.Code)
	require.Equal(t, "No valid open status is configured.", cliErr.Message)
	require.Equal(t, "Add an open status to the destination workflow or update the binding's open status selection, then publish again.", cliErr.Hint)
	require.NotContains(t, fmt.Sprintf("%+v", cliErr), secret)
	pending, pendingErr := env.DB.PendingIssuePublication(t.Context(), project.ID)
	require.NoError(t, pendingErr)
	require.Nil(t, pending)
}
