package daemon_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

type linkSession struct {
	sourcePublishFake
	status  string
	readErr error
}

func (f *linkSession) OpenPublish(_ context.Context, b db.IssueSyncBinding) (issuesync.PublishSession, error) {
	f.opened = append(f.opened, b.SourceKey)
	return f, nil
}
func (f *linkSession) ReadCreated(_ context.Context, identity db.IssuePublicationRemote) (db.IssuePublicationRemote, error) {
	if f.readErr != nil {
		return db.IssuePublicationRemote{}, f.readErr
	}
	return db.IssuePublicationRemote{ExternalID: "remote:" + identity.ExternalID, Status: f.status, RawStatus: &f.status, Version: time.Now().UTC()}, nil
}

func TestIssueStatusLinkAndUnlink(t *testing.T) {
	f := &linkSession{status: "closed"}
	h := newGitHubSyncHandlerHarnessWithOpts(t, gitHubSyncHarnessOpts{publishAdapter: f})
	a, b := enableTwoGitHubSources(t, h)
	i, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: h.project.ID, Title: "Local", Author: "worker"})
	require.NoError(t, err)
	endpoint := func(action, key string) string {
		return issueSyncSourceEndpoint(h.project.ID, "issues/"+i.ShortID+"/"+action, url.Values{"source_key": {key}})
	}
	link := func(key string, code int) {
		resp, raw := postJSON(t, h.server, endpoint("link", key), map[string]any{"actor": "worker", "remote_id": "42"})
		require.Equal(t, code, resp.StatusCode, string(raw))
	}
	link(b.SourceKey, http.StatusConflict)
	_, err = h.store.ImportMappingBySource(t.Context(), h.project.ID, b.SourceKey, "issue", "remote:42")
	require.ErrorIs(t, err, db.ErrNotFound)
	f.status = "open"
	link(b.SourceKey, http.StatusOK)
	link(b.SourceKey, http.StatusOK)
	link(a.SourceKey, http.StatusOK)
	require.Zero(t, f.creates)
	resp, raw := postJSON(t, h.server, endpoint("unlink", b.SourceKey), map[string]any{"actor": "worker"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), `"status":"open"`)
	resp, raw = postJSON(t, h.server, endpoint("unlink", b.SourceKey), map[string]any{"actor": "worker"})
	require.Equal(t, http.StatusNotFound, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), "status link not found")
	resp, raw = postJSON(t, h.server, endpoint("unlink", "github:missing"), map[string]any{"actor": "worker"})
	require.Equal(t, http.StatusNotFound, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), "no GitHub sync source")
	_, err = h.store.ImportMappingBySource(t.Context(), h.project.ID, b.SourceKey, "issue", "remote:42")
	require.ErrorIs(t, err, db.ErrNotFound)
	m, err := h.store.ImportMappingBySource(t.Context(), h.project.ID, a.SourceKey, "issue", "remote:42")
	require.NoError(t, err)
	require.Equal(t, i.ID, *m.IssueID)
}

func TestStatusLinkOnlyEnable(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	body := map[string]any{"config": map[string]any{"owner": "example-owner", "repo": "example-repo"}}
	for _, mode := range []string{"?import_mode=linked", "", "?import_mode=all"} {
		resp, raw := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable")+mode, body)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		var out issueSyncResponseBody
		decodeJSON(t, raw, &out)
		if mode == "?import_mode=all" {
			require.NotContains(t, out.Binding.Config, "link_only")
		} else {
			require.Equal(t, true, out.Binding.Config["link_only"])
		}
	}
}

func TestIssueStatusLinkRemoteErrors(t *testing.T) {
	f := &linkSession{status: "open"}
	h := newGitHubSyncHandlerHarnessWithOpts(t, gitHubSyncHarnessOpts{publishAdapter: f})
	_, b := enableTwoGitHubSources(t, h)
	i, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: h.project.ID, Title: "Local", Author: "worker"})
	require.NoError(t, err)
	endpoint := issueSyncSourceEndpoint(h.project.ID, "issues/"+i.ShortID+"/link", url.Values{"source_key": {b.SourceKey}})
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"validation", issuesync.NewPublicationValidationError(issuesync.PublicationGitHubAdoptionInvalid), 400, "publication_github_adoption_invalid"},
		{"publish validation", &issuesync.PublishError{Code: "publication_github_adoption_invalid"}, 400, "publication_github_adoption_invalid"},
		{"not found", &issuesync.StatusError{HTTPStatus: 404, Message: "secret provider body"}, 404, "issue_sync_remote_not_found"},
		{"gone", &issuesync.StatusError{HTTPStatus: 410, Message: "secret provider body"}, 404, "issue_sync_remote_not_found"},
		{"outage", errors.New("secret provider body"), 502, "issue_sync_remote_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.readErr = tc.err
			resp, raw := postJSON(t, h.server, endpoint, map[string]any{"actor": "worker", "remote_id": "42"})
			require.Equal(t, tc.status, resp.StatusCode, string(raw))
			require.Contains(t, string(raw), tc.code)
			require.NotContains(t, string(raw), "secret provider body")
		})
	}
}

func TestIssuePublishRetryAfterStatusLink(t *testing.T) {
	fake := &linkSession{status: "open"}
	h := newGitHubSyncHandlerHarnessWithOpts(t, gitHubSyncHarnessOpts{publishAdapter: fake})
	first, second := enableTwoGitHubSources(t, h)
	issue, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: h.project.ID, Title: "Native", Author: "worker"})
	require.NoError(t, err)
	publish := func(key string) (*http.Response, []byte) {
		return postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "publish", url.Values{"source_key": {key}}), map[string]any{"issue_ref": issue.ShortID, "actor": "worker"})
	}
	resp, body := publish(first.SourceKey)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	resp, body = postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "issues/"+issue.ShortID+"/link", url.Values{"source_key": {second.SourceKey}}), map[string]any{"actor": "worker", "remote_id": "42"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	resp, body = publish(first.SourceKey)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Contains(t, string(body), "already_published")
	resp, body = publish(second.SourceKey)
	require.NotEqual(t, http.StatusOK, resp.StatusCode, string(body))
	require.Contains(t, string(body), "issue already linked in this source")
	require.Equal(t, 1, fake.creates)
}

func TestLinkOnlyReenableAllRestoresImports(t *testing.T) {
	for _, provider := range []string{"todoist", "twenty"} {
		t.Run(provider, func(t *testing.T) {
			d := openTestDB(t)
			p, err := d.db.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			server := startTestServer(t, daemon.ServerConfig{DB: d.db, TodoistSyncFetcher: &lifecycleTodoist{}, TwentySyncFetcher: newLifecycleTwentyFetcher()})
			body := map[string]any{}
			if provider == "todoist" {
				body["config"] = map[string]any{"project_id": "project123"}
			}
			for _, mode := range []string{"linked", "", "all"} {
				endpoint := issueSyncEndpoint(p.ID, provider, "enable")
				if mode != "" {
					endpoint += "?import_mode=" + mode
				}
				resp, raw := postJSON(t, server, endpoint, body)
				require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
				var out issueSyncResponseBody
				decodeJSON(t, raw, &out)
				if mode == "all" {
					require.NotContains(t, out.Binding.Config, "link_only")
				} else {
					require.Equal(t, true, out.Binding.Config["link_only"])
				}
			}
		})
	}
}
