package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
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
	transport := publicationValidationTransport(func(_ *http.Request) (*http.Response, error) {
		status := http.StatusForbidden
		body := map[string]any{"message": secret, "code": "publication_open_target_required"}
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})
	lookup := func(string) (string, bool) { return secret, true }
	env := testenv.New(t, func(c *daemon.ServerConfig) {
		c.LinearSyncFetcher = linearsync.NewClient(linearsync.ClientConfig{LookupEnv: lookup, Transport: transport})
	})
	dir := initBoundWorkspace(t, env.URL, "https://daemon.example/spoke-project.git")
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
	_, _, err = runCLIWithErr(t, env, dir, "sync", "linear", "publish", issue.ShortID)
	cli, ok := errors.AsType[*cliError](err)
	require.True(t, ok, "%v", err)
	require.Equal(t, "publication_preflight_failed", cli.Code)
	require.Equal(t, "publication preflight failed", cli.Message)
	require.Contains(t, cli.Hint, "Check the binding")
	pending, pendingErr := env.DB.PendingIssuePublication(t.Context(), project.ID)
	require.NoError(t, pendingErr)
	require.Nil(t, pending)
}
