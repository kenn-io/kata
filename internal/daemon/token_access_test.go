package daemon_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func newReadOnlyTokenEnv(t *testing.T) *testenv.Env {
	t.Helper()
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	for plaintext, access := range map[string]db.APITokenAccess{
		"viewer-token": db.APITokenAccessRead,
		"writer-token": db.APITokenAccessWrite,
	} {
		_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
			PlaintextToken: plaintext,
			Actor:          plaintext[:len(plaintext)-len("-token")],
			AdminActor:     db.BootstrapActor,
			Access:         access,
		})
		require.NoError(t, err)
	}
	return env
}

func TestReadOnlyToken_ReadsSucceed(t *testing.T) {
	env := newReadOnlyTokenEnv(t)
	pid := daemontest.MakeProject(t, env, "github.com/test/a", "a")
	daemontest.MakeIssue(t, env, pid, "visible")

	resp, bs := daemontest.EnvDoRaw(t, env, http.MethodGet, daemontest.ProjectPath(pid)+"/issues", nil, daemontest.Bearer("viewer-token"))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", bs)
	assert.Contains(t, string(bs), "visible")

	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/events?after_id=0", nil, daemontest.Bearer("viewer-token"))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", bs)

	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodGet, daemontest.ProjectPath(pid)+"/issue-sync/github/status", nil, daemontest.Bearer("viewer-token"))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", bs)
}

func TestReadOnlyToken_MutationsRefused(t *testing.T) {
	env := newReadOnlyTokenEnv(t)
	pid := daemontest.MakeProject(t, env, "github.com/test/a", "a")
	daemontest.MakeIssue(t, env, pid, "existing")

	resp, bs := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(pid)+"/issues",
		map[string]any{"actor": "viewer", "title": "new"}, daemontest.Bearer("viewer-token"))
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusForbidden, "token_read_only")
	issues, err := env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: pid})
	require.NoError(t, err)
	assert.Len(t, issues, 1)

	// Without the read-only middleware, token administration would answer
	// 404 from the owner-only check: this refusal comes only from the
	// middleware.
	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/tokens",
		map[string]any{"actor": "someone"}, daemontest.Bearer("viewer-token"))
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusForbidden, "token_read_only")

	// The refusal runs before project authorization, so it does not reveal
	// whether a project exists.
	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(pid+1000)+"/issues",
		map[string]any{"actor": "viewer", "title": "new"}, daemontest.Bearer("viewer-token"))
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusForbidden, "token_read_only")

	// A writer on the same daemon is unaffected.
	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(pid)+"/issues",
		map[string]any{"actor": "writer", "title": "new"}, daemontest.Bearer("writer-token"))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", bs)
}

func TestReadOnlyToken_SelfAuthenticatedMutationRefused(t *testing.T) {
	env := newReadOnlyTokenEnv(t)
	pid := daemontest.MakeProject(t, env, "github.com/test/a", "a")
	issue := daemontest.MakeIssue(t, env, pid, "claimable")

	// claimIssue is a self-authenticated mutating route: the bearer middleware
	// still resolves the identity token into context so the read-only middleware
	// refuses it before the handler or project lookup runs.
	resp, bs := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(pid, issue.ShortID, "actions/claim"),
		map[string]any{"actor": "viewer"}, daemontest.Bearer("viewer-token"))
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusForbidden, "token_read_only")
	stored, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Nil(t, stored.Owner)

	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(pid+1000, issue.ShortID, "actions/claim"),
		map[string]any{"actor": "viewer"}, daemontest.Bearer("viewer-token"))
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusForbidden, "token_read_only")

	// A write token reaches the same self-authenticated route and claims the issue.
	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(pid, issue.ShortID, "actions/claim"),
		map[string]any{"actor": "writer"}, daemontest.Bearer("writer-token"))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", bs)
	stored, err = env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.Owner)
	assert.Equal(t, "writer", *stored.Owner)
}

func TestReadOnlyToken_ResolvesProjectWithoutAttachingAlias(t *testing.T) {
	env := newReadOnlyTokenEnv(t)
	project, err := env.DB.CreateProject(t.Context(), "target")
	require.NoError(t, err)

	resp, bs := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/projects/resolve",
		map[string]any{
			"name":  "target",
			"alias": map[string]any{"identity": "github.com/example/target", "kind": "git"},
		}, daemontest.Bearer("viewer-token"))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", bs)
	var resolved struct {
		Project struct {
			ID int64 `json:"id"`
		} `json:"project"`
	}
	require.NoError(t, json.Unmarshal(bs, &resolved))
	assert.Equal(t, project.ID, resolved.Project.ID)
	aliases, err := env.DB.ProjectAliases(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Empty(t, aliases)

	// A folder that is not a workspace gets the same answer a write token
	// gets, so the TUI can fall back to the projects view.
	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/projects/resolve",
		map[string]any{"start_path": t.TempDir()}, daemontest.Bearer("viewer-token"))
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusNotFound, "project_not_initialized")

	// A .kata.toml workspace whose project is already registered resolves by
	// its recorded project name without attaching a local alias.
	workspace := t.TempDir()
	testfix.WriteKataToml(t, workspace, "target")
	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/projects/resolve",
		map[string]any{"start_path": workspace}, daemontest.Bearer("viewer-token"))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", bs)
	require.NoError(t, json.Unmarshal(bs, &resolved))
	assert.Equal(t, project.ID, resolved.Project.ID)
	aliases, err = env.DB.ProjectAliases(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Empty(t, aliases)

	// A .kata.toml workspace whose project is not registered fails cleanly
	// without creating or attaching anything.
	unregisteredWorkspace := t.TempDir()
	testfix.WriteKataToml(t, unregisteredWorkspace, "unregistered")
	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/projects/resolve",
		map[string]any{"start_path": unregisteredWorkspace}, daemontest.Bearer("viewer-token"))
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusNotFound, "project_not_initialized")
	_, err = env.DB.ProjectByName(t.Context(), "unregistered")
	assert.ErrorIs(t, err, db.ErrNotFound)

	// A .kata.toml workspace with a stale project name whose alias is already
	// registered resolves the bound project without repairing .kata.toml on disk.
	staleWorkspace := t.TempDir()
	testfix.WriteKataToml(t, staleWorkspace, "stale-name")
	staleTomlPath := filepath.Join(staleWorkspace, ".kata.toml")
	beforeToml, err := os.ReadFile(staleTomlPath) //nolint:gosec // staleTomlPath is a test-owned temp path.
	require.NoError(t, err)
	_, err = env.DB.AttachAlias(t.Context(), project.ID, "local://"+staleWorkspace, "local")
	require.NoError(t, err)
	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/projects/resolve",
		map[string]any{"start_path": staleWorkspace}, daemontest.Bearer("viewer-token"))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", bs)
	require.NoError(t, json.Unmarshal(bs, &resolved))
	assert.Equal(t, project.ID, resolved.Project.ID)
	afterToml, err := os.ReadFile(staleTomlPath) //nolint:gosec // staleTomlPath is a test-owned temp path.
	require.NoError(t, err)
	assert.Equal(t, string(beforeToml), string(afterToml))

	// Discovery in a git folder only reads: an unregistered git folder fails
	// cleanly, and a registered alias resolves.
	gitDir := testfix.InitGitRepo(t)
	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/projects/resolve",
		map[string]any{"start_path": gitDir}, daemontest.Bearer("viewer-token"))
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusNotFound, "project_not_initialized")
	_, err = env.DB.AttachAlias(t.Context(), project.ID, "local://"+gitDir, "local")
	require.NoError(t, err)
	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/projects/resolve",
		map[string]any{"start_path": gitDir}, daemontest.Bearer("viewer-token"))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", bs)
	require.NoError(t, json.Unmarshal(bs, &resolved))
	assert.Equal(t, project.ID, resolved.Project.ID)
}

func TestReadOnlyToken_InstanceReportsAccess(t *testing.T) {
	env := newReadOnlyTokenEnv(t)
	for token, want := range map[string]struct {
		access   string
		writable bool
	}{
		"viewer-token": {access: "read", writable: false},
		"writer-token": {access: "write", writable: true},
	} {
		resp, bs := daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/instance", nil, daemontest.Bearer(token))
		require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", bs)
		var body struct {
			Auth struct {
				Access string `json:"access"`
			} `json:"auth"`
			WebUICapabilities struct {
				Writable bool `json:"writable"`
			} `json:"web_ui_capabilities"`
		}
		require.NoError(t, json.Unmarshal(bs, &body))
		assert.Equal(t, want.access, body.Auth.Access, token)
		assert.Equal(t, want.writable, body.WebUICapabilities.Writable, token)
	}
}

func TestCreateToken_ReadAccess(t *testing.T) {
	// A local no-auth daemon may pre-provision write tokens, but a read-only
	// token needs identity mode like a scoped one.
	local := testenv.New(t)
	resp, bs := daemontest.EnvDoRaw(t, local, http.MethodPost, "/api/v1/tokens",
		map[string]any{"actor": "viewer", "access": "read"}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusConflict, "token_identity_mode_required")
	resp, bs = daemontest.EnvDoRaw(t, local, http.MethodPost, "/api/v1/tokens",
		map[string]any{"actor": "writer"}, nil)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", bs)

	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	for access, want := range map[string]string{"read": "read", "": "write"} {
		body := map[string]any{"actor": "viewer"}
		if access != "" {
			body["access"] = access
		}
		resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/tokens", body, daemontest.Bearer("bootstrap-token"))
		require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", bs)
		var created struct {
			Token struct {
				Access string `json:"access"`
			} `json:"token"`
		}
		require.NoError(t, json.Unmarshal(bs, &created))
		assert.Equal(t, want, created.Token.Access)
	}
}
