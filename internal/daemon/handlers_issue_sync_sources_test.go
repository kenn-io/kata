package daemon_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/githubsync"
)

func issueSyncSourceEndpoint(projectID int64, action string, query url.Values) string {
	return githubSyncEndpoint(projectID, action) + "?" + query.Encode()
}

func enableTwoGitHubSources(t *testing.T, h *gitHubSyncHandlerHarness) (issueSyncBindingOut, issueSyncBindingOut) {
	t.Helper()
	h.fetcher.repo = githubsync.Repository{NodeID: "R_api", ID: 1, FullName: "example-org/api"}
	resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), map[string]any{
		"config":   map[string]any{"owner": "example-org", "repo": "api", "title_prefix": false},
		"interval": "2m",
	})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "first enable: %s", body)
	var first issueSyncResponseBody
	decodeJSON(t, body, &first)

	h.fetcher.repo = githubsync.Repository{NodeID: "R_web", ID: 2, FullName: "example-org/web"}
	webConfig := map[string]any{"config": map[string]any{"owner": "example-org", "repo": "web"}}
	resp, body = postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), webConfig)
	envelope := assertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
	assert.Contains(t, envelope.Error.Message, "--add-source")

	resp, body = postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "enable", url.Values{"add_source": {"true"}}), webConfig)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "add source: %s", body)
	var second issueSyncResponseBody
	decodeJSON(t, body, &second)
	require.NotNil(t, second.Binding)
	assert.Equal(t, "github:R_web", second.Binding.SourceKey)
	assert.NotEqual(t, first.Binding.ID, second.Binding.ID)
	assert.Equal(t, 300, second.Binding.IntervalSeconds, "a new source starts from defaults, not the other source's settings")
	assert.Equal(t, true, second.Binding.Config["title_prefix"])
	return *first.Binding, *second.Binding
}

func TestIssueSyncSources_UnselectedRequestsAreAmbiguousWithTwoSources(t *testing.T) {
	h := newGitHubSyncHandlerHarnessWithFakeRunner(t)
	enableTwoGitHubSources(t, h)

	check := func(resp *http.Response, body []byte) {
		t.Helper()
		envelope := assertAPIError(t, resp.StatusCode, body, http.StatusConflict, "issue_sync_source_ambiguous")
		assert.Contains(t, envelope.Error.Message, "github:R_api (example-org/api)")
		assert.Contains(t, envelope.Error.Message, "github:R_web (example-org/web)")
		assert.Equal(t, []any{"github:R_api", "github:R_web"}, envelope.Error.Data["source_keys"])
	}
	issue, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: h.project.ID, Title: "Native", Author: "worker"})
	require.NoError(t, err)
	check(postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "publish"), map[string]any{"issue_ref": issue.ShortID, "actor": "worker"}))
	check(getStatusBody(t, h.server, githubSyncEndpoint(h.project.ID, "status")))
	check(postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "once"), map[string]any{}))
	check(postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), map[string]any{"config": map[string]any{"owner": "example-org", "repo": "web"}}))
	check(postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "disable"), map[string]any{}))
	assert.Equal(t, 0, h.runnerRunCount())

	resp, body := postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "disable", url.Values{"source_key": {"github:R_web"}}), map[string]any{})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "disable: %s", body)
	check(getStatusBody(t, h.server, githubSyncEndpoint(h.project.ID, "status")))
}

func TestIssueSyncSources_SourceKeySelectsOneSource(t *testing.T) {
	h := newGitHubSyncHandlerHarnessWithFakeRunner(t)
	api, web := enableTwoGitHubSources(t, h)
	selectWeb := url.Values{"source_key": {web.SourceKey}}

	resp, body := getStatusBody(t, h.server, issueSyncSourceEndpoint(h.project.ID, "status", selectWeb))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "status: %s", body)
	var status issueSyncResponseBody
	decodeJSON(t, body, &status)
	require.NotNil(t, status.Binding)
	assert.Equal(t, web.ID, status.Binding.ID)
	assert.Equal(t, web.ID, status.Status.BindingID)

	missing := url.Values{"source_key": {"github:R_missing"}}
	resp, body = getStatusBody(t, h.server, issueSyncSourceEndpoint(h.project.ID, "status", missing))
	envelope := assertAPIError(t, resp.StatusCode, body, http.StatusNotFound, "issue_sync_not_found")
	assert.Contains(t, envelope.Error.Message, "github:R_api")
	resp, body = postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "disable", missing), map[string]any{})
	assertAPIError(t, resp.StatusCode, body, http.StatusNotFound, "issue_sync_not_found")
	resp, body = postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "once", missing), map[string]any{})
	assertAPIError(t, resp.StatusCode, body, http.StatusNotFound, "issue_sync_not_found")

	webBinding, err := h.store.IssueSyncBindingByID(t.Context(), web.ID)
	require.NoError(t, err)
	h.runnerResult = githubsync.RunResult{Binding: webBinding}
	resp, body = postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "once", selectWeb), map[string]any{})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "once: %s", body)
	assert.Equal(t, []int64{web.ID}, h.runnerBindingIDs())

	resp, body = postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "disable", selectWeb), map[string]any{})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "disable: %s", body)
	var disabled issueSyncResponseBody
	decodeJSON(t, body, &disabled)
	assert.Equal(t, web.ID, disabled.Binding.ID)
	assert.False(t, disabled.Binding.Enabled)
	stored, err := h.store.IssueSyncBindingByID(t.Context(), api.ID)
	require.NoError(t, err)
	assert.True(t, stored.Enabled, "disabling one source leaves the other running")

	h.fetcher.repo = githubsync.Repository{NodeID: "R_web", ID: 2, FullName: "example-org/web"}
	resp, body = postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "enable", selectWeb), map[string]any{
		"config": map[string]any{"owner": "example-org", "repo": "web"}, "interval": "10m",
	})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "selected enable: %s", body)
	var reenabled issueSyncResponseBody
	decodeJSON(t, body, &reenabled)
	assert.Equal(t, web.ID, reenabled.Binding.ID)
	assert.True(t, reenabled.Binding.Enabled)
	assert.Equal(t, 600, reenabled.Binding.IntervalSeconds)
	stored, err = h.store.IssueSyncBindingByID(t.Context(), api.ID)
	require.NoError(t, err)
	assert.Equal(t, 120, stored.IntervalSeconds)
}

func TestIssueSyncSources_EnableSelectorErrors(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	api, web := enableTwoGitHubSources(t, h)
	apiConfig := map[string]any{"config": map[string]any{"owner": "example-org", "repo": "api"}}

	resp, body := postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "enable", url.Values{"add_source": {"true"}, "source_key": {web.SourceKey}}), apiConfig)
	assertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")

	h.fetcher.repo = githubsync.Repository{NodeID: "R_api", ID: 1, FullName: "example-org/api"}
	resp, body = postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "enable", url.Values{"add_source": {"true"}}), apiConfig)
	envelope := assertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
	assert.Contains(t, envelope.Error.Message, "already exists")

	resp, body = postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "disable", url.Values{"source_key": {api.SourceKey}}), map[string]any{})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	resp, body = postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "enable", url.Values{"add_source": {"true"}}), apiConfig)
	envelope = assertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
	assert.Contains(t, envelope.Error.Message, "already exists")

	resp, body = postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "enable", url.Values{"source_key": {web.SourceKey}}), apiConfig)
	envelope = assertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
	assert.Contains(t, envelope.Error.Message, api.SourceKey)
	stored, err := h.store.IssueSyncBindingByID(t.Context(), web.ID)
	require.NoError(t, err)
	assert.Equal(t, web.RemoteID, stored.RemoteID)
	assert.Equal(t, web.IntervalSeconds, stored.IntervalSeconds)
	stored, err = h.store.IssueSyncBindingByID(t.Context(), api.ID)
	require.NoError(t, err)
	assert.Equal(t, api.IntervalSeconds, stored.IntervalSeconds, "a mismatched selector writes nothing")
}

func TestIssueSyncSources_SoleSourceAndFirstEnable(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	webConfig := map[string]any{"config": map[string]any{"owner": "example-org", "repo": "web"}}
	h.fetcher.repo = githubsync.Repository{NodeID: "R_web", ID: 2, FullName: "example-org/web"}

	resp, body := postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "enable", url.Values{"source_key": {"github:R_web"}}), webConfig)
	missing := assertAPIError(t, resp.StatusCode, body, http.StatusNotFound, "issue_sync_not_found")
	assert.Contains(t, missing.Error.Message, "add_source")
	resp, body = getStatusBody(t, h.server, issueSyncSourceEndpoint(h.project.ID, "status", url.Values{"source_key": {"github:R_web"}}))
	assertAPIError(t, resp.StatusCode, body, http.StatusNotFound, "issue_sync_not_found")

	resp, body = postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "enable", url.Values{"add_source": {"true"}}), webConfig)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "add first source: %s", body)
	resp, body = getStatusBody(t, h.server, githubSyncEndpoint(h.project.ID, "status"))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "sole status: %s", body)
	var status issueSyncResponseBody
	decodeJSON(t, body, &status)
	require.NotNil(t, status.Binding)
	assert.Equal(t, "github:R_web", status.Binding.SourceKey)
}

// Explicit invalid selectors must never fall back to the sole source.
func TestIssueSyncSources_InvalidSelectorHasNoSideEffects(t *testing.T) {
	h := newGitHubSyncHandlerHarnessWithFakeRunner(t)
	h.fetcher.repo = githubsync.Repository{NodeID: "R_api", ID: 1, FullName: "example-org/api"}
	config := map[string]any{"config": map[string]any{"owner": "example-org", "repo": "api"}}
	resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), config)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "%s", body)
	var enabled issueSyncResponseBody
	decodeJSON(t, body, &enabled)
	issue, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: h.project.ID, Title: "Native", Author: "worker"})
	require.NoError(t, err)
	before, err := h.store.IssueSyncBindingByID(t.Context(), enabled.Binding.ID)
	require.NoError(t, err)
	wakes := h.wakeCount()
	for _, query := range []string{"source_key=", "source_key=%ZZ", "source_key=github%3AR_api&source_key=github%3AR_api", "source_key=&source_key=github%3AR_api"} {
		for _, action := range []string{"enable", "disable", "status", "once", "publish"} {
			t.Run(action+"/"+query, func(t *testing.T) {
				endpoint := githubSyncEndpoint(h.project.ID, action) + "?" + query
				var response *http.Response
				var raw []byte
				switch action {
				case "status":
					response, raw = getStatusBody(t, h.server, endpoint)
				case "enable":
					response, raw = postJSON(t, h.server, endpoint, config)
				case "publish":
					response, raw = postJSON(t, h.server, endpoint, map[string]any{"issue_ref": issue.ShortID, "actor": "worker"})
				default:
					response, raw = postJSON(t, h.server, endpoint, map[string]any{})
				}
				assertAPIError(t, response.StatusCode, raw, http.StatusBadRequest, "validation")
			})
		}
	}
	after, err := h.store.IssueSyncBindingByID(t.Context(), before.ID)
	require.NoError(t, err)
	assert.Equal(t, before, after)
	status, err := h.store.IssueSyncStatusByBinding(t.Context(), before.ID)
	require.NoError(t, err)
	assert.Nil(t, status.SyncStartedAt)
	pending, err := h.store.(db.IssuePublicationStore).PendingIssuePublication(t.Context(), h.project.ID)
	require.NoError(t, err)
	assert.Nil(t, pending)
	assert.Equal(t, wakes, h.wakeCount())
	assert.Zero(t, h.runnerRunCount())
}

func TestIssueSyncSources_ImportIsolation(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	first, second := enableTwoGitHubSources(t, h)
	for _, binding := range []issueSyncBindingOut{first, second} {
		h.fetcher.repo = githubsync.Repository{NodeID: strings.TrimPrefix(binding.SourceKey, "github:"), FullName: binding.DisplayName}
		h.fetcher.issues = []githubsync.Issue{{ID: 1001, Number: 7, Title: binding.DisplayName, State: "open", HTMLURL: "https://github.com/" + binding.DisplayName + "/issues/7"}}
		resp, body := postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "once", url.Values{"source_key": {binding.SourceKey}}), map[string]any{})
		require.Equalf(t, http.StatusOK, resp.StatusCode, "%s", body)
	}
	a, err := h.store.ImportMappingBySource(t.Context(), h.project.ID, first.SourceKey, "issue", "issue-id:1001")
	require.NoError(t, err)
	b, err := h.store.ImportMappingBySource(t.Context(), h.project.ID, second.SourceKey, "issue", "issue-id:1001")
	require.NoError(t, err)
	require.NotNil(t, a.IssueID)
	require.NotNil(t, b.IssueID)
	require.NotEqual(t, *a.IssueID, *b.IssueID)
}

func TestIssueSyncSources_GitHubHostIdentity(t *testing.T) {
	t.Setenv("KATA_GITHUB_SYNC_ALLOWED_HOSTS", "enterprise.example")
	h := newGitHubSyncHandlerHarness(t)
	h.fetcher.repo = githubsync.Repository{NodeID: "R_same", ID: 1, FullName: "example-org/api"}
	config := func(host string) map[string]any {
		return map[string]any{"config": map[string]any{"host": host, "owner": "example-org", "repo": "api"}}
	}
	resp, body := postJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), config("github.com"))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	resp, body = postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "enable", url.Values{"source_key": {"github:R_same"}}), config("enterprise.example"))
	assertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
	resp, body = postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "enable", url.Values{"add_source": {"true"}}), config("enterprise.example"))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var out issueSyncResponseBody
	decodeJSON(t, body, &out)
	require.Equal(t, "github:enterprise.example:R_same", out.Binding.SourceKey)
	require.Equal(t, "R_same", out.Binding.RemoteID)
}

func TestIssueSyncSources_GitHubLegacyEnterpriseBinding(t *testing.T) {
	t.Setenv("KATA_GITHUB_SYNC_ALLOWED_HOSTS", "enterprise.example")
	h := newGitHubSyncHandlerHarness(t)
	h.fetcher.repo = githubsync.Repository{NodeID: "R_legacy", ID: 1, FullName: "example-org/api"}
	_, err := h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: h.project.ID, Provider: "github", SourceKey: "github:R_legacy", RemoteID: "R_legacy", DisplayName: "example-org/api", Config: mustDaemonGitHubSyncConfig(t, "enterprise.example", "example-org", "api", 1), IntervalSeconds: 300})
	require.NoError(t, err)
	config := map[string]any{"config": map[string]any{"host": "enterprise.example", "owner": "example-org", "repo": "api"}}
	resp, body := postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "enable", url.Values{"source_key": {"github:R_legacy"}}), config)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	resp, body = postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "enable", url.Values{"add_source": {"true"}}), config)
	envelope := assertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
	require.Contains(t, envelope.Error.Message, "already exists")
}

func TestIssueSyncSources_GitHubEnterpriseHostDefaultsAndLegacyCollision(t *testing.T) {
	t.Setenv("KATA_GITHUB_SYNC_ALLOWED_HOSTS", "enterprise.example")
	h := newGitHubSyncHandlerHarness(t)
	h.fetcher.repo = githubsync.Repository{NodeID: "R_legacy", ID: 1, FullName: "example-org/api"}
	_, err := h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: h.project.ID, Provider: "github", SourceKey: "github:R_legacy", RemoteID: "R_legacy", DisplayName: "example-org/api", Config: mustDaemonGitHubSyncConfig(t, "enterprise.example", "example-org", "api", 1), IntervalSeconds: 300})
	require.NoError(t, err)
	config := map[string]any{"config": map[string]any{"owner": "example-org", "repo": "api"}}
	resp, body := postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "enable", url.Values{"source_key": {"github:R_legacy"}}), config)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Equal(t, "enterprise.example", h.fetcher.repositoryCallLog[len(h.fetcher.repositoryCallLog)-1].host)
	resp, body = postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "enable", url.Values{"add_source": {"true"}}), config)
	envelope := assertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
	require.Contains(t, envelope.Error.Message, "legacy")
	require.NotContains(t, envelope.Error.Message, "already exists")
	stored, err := h.store.IssueSyncBindingBySource(t.Context(), h.project.ID, "github", "github:R_legacy")
	require.NoError(t, err)
	decoded, err := githubsync.DecodeConfig(stored.Config)
	require.NoError(t, err)
	require.Equal(t, "enterprise.example", decoded.Host)
}
