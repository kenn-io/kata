package webapi_test

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func TestIssueScopedTokenNarrowsBrowserSnapshotAndReferences(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, env.DB, project.ID, "Root", nil)
	child := testfix.CreateIssue(t, env.DB, project.ID, "Child", &root)
	outside := testfix.CreateIssue(t, env.DB, project.ID, "Outside", nil)
	expiresAt := time.Now().UTC().Add(time.Hour)
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "worker-token", Actor: "worker-a", AdminActor: db.BootstrapActor,
		Scope: &db.APITokenScope{
			Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID,
		},
		ExpiresAt: &expiresAt,
	})
	require.NoError(t, err)
	headers := map[string]string{"Authorization": "Bearer worker-token"}
	// Warm the shared snapshot caches under broad authority first. A scoped
	// request on the same server must still execute against its own candidate set.
	wideResp, wideBody := daemontest.EnvDoRaw(t, env, http.MethodGet,
		"/api/v1/ui/snapshot?view=all-open&limit=1&include_graph=true&selected_issue_uid="+child.UID, nil,
		map[string]string{"Authorization": "Bearer bootstrap-token"})
	require.Equalf(t, http.StatusOK, wideResp.StatusCode, "body: %s", wideBody)

	resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet,
		"/api/v1/ui/snapshot?view=all-open&limit=1&include_graph=true&selected_issue_uid="+child.UID, nil, headers)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	var snapshot struct {
		Catalog []struct {
			Project map[string]any `json:"project"`
		} `json:"catalog"`
		Collection []db.UIIssue `json:"collection"`
		Graph      struct {
			Issues []db.UIIssue `json:"issues"`
		} `json:"graph"`
	}
	require.NoError(t, json.Unmarshal(body, &snapshot))
	require.Len(t, snapshot.Catalog, 1)
	daemontest.AssertMinimalScopedProject(t, snapshot.Catalog[0].Project, project)
	require.Len(t, snapshot.Collection, 1)
	require.Equal(t, child.UID, snapshot.Collection[0].UID)
	require.ElementsMatch(t, []string{root.UID, child.UID}, daemontest.UIIssueUIDs(snapshot.Graph.Issues))

	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet,
		"/api/v1/ui/snapshot?view=all-open&selected_issue_uid="+outside.UID, nil, headers)
	daemontest.AssertAPIError(t, resp.StatusCode, body, http.StatusNotFound, "issue_not_found")

	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet,
		"/api/v1/ui/references?q=Outside", nil, headers)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	var references struct {
		Projects []map[string]any      `json:"projects"`
		Issues   []db.UIIssueReference `json:"issues"`
	}
	require.NoError(t, json.Unmarshal(body, &references))
	require.Empty(t, references.Issues)

	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet,
		"/api/v1/ui/references", nil, headers)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	require.NoError(t, json.Unmarshal(body, &references))
	require.Len(t, references.Projects, 1)
	daemontest.AssertMinimalScopedProject(t, references.Projects[0], project)

	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet,
		"/api/v1/ui/issue-reference?project_id="+strconv.FormatInt(project.ID, 10)+"&ref="+outside.ShortID,
		nil, headers)
	daemontest.AssertAPIError(t, resp.StatusCode, body, http.StatusNotFound, "issue_not_found")
}

// TestIssueScopedSnapshotETagReturns304WithoutProjectionReads pins the scoped
// conditional-request contract: the validator is derived from the live
// durable cursor plus the scope-normalized intent, so a matching
// If-None-Match returns 304 after authorization and cursor validation but
// before any projection read; a moved cursor invalidates it.
func TestIssueScopedSnapshotETagReturns304WithoutProjectionReads(t *testing.T) {
	instrumented := &projectionCountingUIStore{}
	env := testenv.New(t,
		testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity(),
		testenv.Option(func(cfg *httpd.Config) {
			instrumented.Storage = cfg.DB
			instrumented.UIStore = cfg.DB.(db.UIStore)
			cfg.DB = instrumented
			cfg.UIStore = instrumented
		}),
	)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, env.DB, project.ID, "Root", nil)
	child := testfix.CreateIssue(t, env.DB, project.ID, "Child", &root)
	expiresAt := time.Now().UTC().Add(time.Hour)
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "worker-token", Actor: "worker-a", AdminActor: db.BootstrapActor,
		Scope: &db.APITokenScope{
			Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID,
		},
		ExpiresAt: &expiresAt,
	})
	require.NoError(t, err)
	headers := map[string]string{"Authorization": "Bearer worker-token"}
	query := "/api/v1/ui/snapshot?view=all-open"

	resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, query, nil, headers)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	etag := resp.Header.Get("ETag")
	require.NotEmpty(t, etag)

	// A matching If-None-Match returns 304 without building the projection.
	instrumented.snapshotReads.Store(0)
	instrumented.subtreeReads.Store(0)
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet, query, nil,
		map[string]string{"Authorization": "Bearer worker-token", "If-None-Match": etag})
	require.Equalf(t, http.StatusNotModified, resp.StatusCode, "body: %s", body)
	require.Empty(t, body)
	require.Zero(t, instrumented.snapshotReads.Load(),
		"a matching scoped If-None-Match must not perform projection reads")
	require.Zero(t, instrumented.subtreeReads.Load(),
		"a matching scoped If-None-Match must not traverse subtree membership")

	// The scoped validator is scope-normalized: the same request shape under
	// broad authority derives a different ETag.
	wideResp, wideBody := daemontest.EnvDoRaw(t, env, http.MethodGet, query, nil,
		map[string]string{"Authorization": "Bearer bootstrap-token"})
	require.Equalf(t, http.StatusOK, wideResp.StatusCode, "body: %s", wideBody)
	require.NotEqual(t, etag, wideResp.Header.Get("ETag"))

	// A broad validator cannot authorize selecting an issue outside the token scope.
	other, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	otherIssue := testfix.CreateIssue(t, env.DB, other.ID, "Other issue", nil)
	otherQuery := "/api/v1/ui/snapshot?view=all-open&selected_issue_uid=" + otherIssue.UID
	wideResp, wideBody = daemontest.EnvDoRaw(t, env, http.MethodGet, otherQuery, nil, map[string]string{"Authorization": "Bearer bootstrap-token"})
	require.Equalf(t, http.StatusOK, wideResp.StatusCode, "body: %s", wideBody)
	scopedResp, scopedBody := daemontest.EnvDoRaw(t, env, http.MethodGet, otherQuery, nil, map[string]string{"Authorization": "Bearer worker-token", "If-None-Match": wideResp.Header.Get("ETag")})
	require.Equalf(t, http.StatusNotFound, scopedResp.StatusCode, "body: %s", scopedBody)

	// A moved durable cursor invalidates the scoped validator: the next
	// conditional request rebuilds the snapshot instead of returning 304.
	_, _, err = env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "New child", Author: "user-a",
		Links: []db.InitialLink{{Type: "parent", ToNumber: root.ID}},
	})
	require.NoError(t, err)
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet, query, nil,
		map[string]string{"Authorization": "Bearer worker-token", "If-None-Match": etag})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	require.Positive(t, instrumented.snapshotReads.Load())
	require.Positive(t, instrumented.subtreeReads.Load())
	var snapshot struct {
		Cursor int64 `json:"cursor"`
	}
	require.NoError(t, json.Unmarshal(body, &snapshot))
	require.NotEqual(t, child.Revision, snapshot.Cursor, "sanity: cursor is an event id")
}

func TestUISnapshotSpokeETagReturns304WithoutProjectionReads(t *testing.T) {
	instrumented := &projectionCountingUIStore{}
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.Option(func(cfg *httpd.Config) {
		instrumented.Storage = cfg.DB
		instrumented.UIStore = cfg.DB.(db.UIStore)
		cfg.DB = instrumented
		cfg.UIStore = instrumented
	}))
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue := testfix.CreateIssue(t, env.DB, project.ID, "Issue", nil)
	_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "operator"})
	require.NoError(t, err)
	query := "/api/v1/ui/snapshot?view=all-open&selected_issue_uid=" + issue.UID
	headers := map[string]string{"Authorization": "Bearer bootstrap-token"}
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, query, nil, headers)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	var snapshot struct {
		Capabilities struct {
			Attachments bool `json:"attachments"`
		} `json:"capabilities"`
	}
	require.NoError(t, json.Unmarshal(body, &snapshot))
	require.True(t, snapshot.Capabilities.Attachments)
	etag := resp.Header.Get("ETag")
	require.NotEmpty(t, etag)
	instrumented.snapshotReads.Store(0)
	instrumented.subtreeReads.Store(0)
	instrumented.issueReads.Store(0)
	instrumented.projectReads.Store(0)
	instrumented.scopeReads.Store(0)
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet, query, nil, map[string]string{"Authorization": "Bearer bootstrap-token", "If-None-Match": etag})
	require.Equalf(t, http.StatusNotModified, resp.StatusCode, "body: %s", body)
	require.Empty(t, body)
	require.Zero(t, instrumented.snapshotReads.Load())
	require.Zero(t, instrumented.subtreeReads.Load())
	require.Zero(t, instrumented.issueReads.Load())
	require.Zero(t, instrumented.projectReads.Load())
	require.Zero(t, instrumented.scopeReads.Load())
}
