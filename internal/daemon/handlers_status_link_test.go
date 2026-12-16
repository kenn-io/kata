package daemon_test

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

type linkSession struct {
	sourcePublishFake
	status string
}

func (f *linkSession) OpenPublish(_ context.Context, b db.IssueSyncBinding) (issuesync.PublishSession, error) {
	f.opened = append(f.opened, b.SourceKey)
	return f, nil
}
func (f *linkSession) ReadCreated(_ context.Context, identity db.IssuePublicationRemote) (db.IssuePublicationRemote, error) {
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
