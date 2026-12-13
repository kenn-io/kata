package daemon_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	pid := mkProject(t, env, "github.com/test/a", "a")
	mkIssue(t, env, pid, "visible")

	resp, bs := envDoRaw(t, env, http.MethodGet, projectPath(pid)+"/issues", nil, bearer("viewer-token"))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", bs)
	assert.Contains(t, string(bs), "visible")

	resp, bs = envDoRaw(t, env, http.MethodGet, "/api/v1/events?after_id=0", nil, bearer("viewer-token"))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", bs)

	resp, bs = envDoRaw(t, env, http.MethodGet, projectPath(pid)+"/issue-sync/github/status", nil, bearer("viewer-token"))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", bs)
}

func TestReadOnlyToken_MutationsRefused(t *testing.T) {
	env := newReadOnlyTokenEnv(t)
	pid := mkProject(t, env, "github.com/test/a", "a")
	mkIssue(t, env, pid, "existing")

	resp, bs := envDoRaw(t, env, http.MethodPost, projectPath(pid)+"/issues",
		map[string]any{"actor": "viewer", "title": "new"}, bearer("viewer-token"))
	assertAPIError(t, resp.StatusCode, bs, http.StatusForbidden, "token_read_only")
	issues, err := env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: pid})
	require.NoError(t, err)
	assert.Len(t, issues, 1)

	// Without the read-only middleware, token administration would answer
	// 404 from the owner-only check: this refusal comes only from the
	// middleware.
	resp, bs = envDoRaw(t, env, http.MethodPost, "/api/v1/tokens",
		map[string]any{"actor": "someone"}, bearer("viewer-token"))
	assertAPIError(t, resp.StatusCode, bs, http.StatusForbidden, "token_read_only")

	// The refusal runs before project authorization, so it does not reveal
	// whether a project exists.
	resp, bs = envDoRaw(t, env, http.MethodPost, projectPath(pid+1000)+"/issues",
		map[string]any{"actor": "viewer", "title": "new"}, bearer("viewer-token"))
	assertAPIError(t, resp.StatusCode, bs, http.StatusForbidden, "token_read_only")

	// A writer on the same daemon is unaffected.
	resp, bs = envDoRaw(t, env, http.MethodPost, projectPath(pid)+"/issues",
		map[string]any{"actor": "writer", "title": "new"}, bearer("writer-token"))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", bs)
}

func TestReadOnlyToken_ResolvesProjectWithoutAttachingAlias(t *testing.T) {
	env := newReadOnlyTokenEnv(t)
	project, err := env.DB.CreateProject(t.Context(), "target")
	require.NoError(t, err)

	resp, bs := envDoRaw(t, env, http.MethodPost, "/api/v1/projects/resolve",
		map[string]any{
			"name":  "target",
			"alias": map[string]any{"identity": "github.com/example/target", "kind": "git"},
		}, bearer("viewer-token"))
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
	resp, bs = envDoRaw(t, env, http.MethodPost, "/api/v1/projects/resolve",
		map[string]any{"start_path": t.TempDir()}, bearer("viewer-token"))
	assertAPIError(t, resp.StatusCode, bs, http.StatusNotFound, "project_not_initialized")

	// Discovery in a workspace attaches a local alias, so it is refused.
	workspace := t.TempDir()
	testfix.WriteKataToml(t, workspace, "target")
	resp, bs = envDoRaw(t, env, http.MethodPost, "/api/v1/projects/resolve",
		map[string]any{"start_path": workspace}, bearer("viewer-token"))
	assertAPIError(t, resp.StatusCode, bs, http.StatusForbidden, "token_read_only")
	aliases, err = env.DB.ProjectAliases(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Empty(t, aliases)

	// Discovery in a git folder only reads, so its registered alias resolves.
	gitDir := testfix.InitGitRepo(t)
	_, err = env.DB.AttachAlias(t.Context(), project.ID, "local://"+gitDir, "local")
	require.NoError(t, err)
	resp, bs = envDoRaw(t, env, http.MethodPost, "/api/v1/projects/resolve",
		map[string]any{"start_path": gitDir}, bearer("viewer-token"))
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
		resp, bs := envDoRaw(t, env, http.MethodGet, "/api/v1/instance", nil, bearer(token))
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
	resp, bs := envDoRaw(t, local, http.MethodPost, "/api/v1/tokens",
		map[string]any{"actor": "viewer", "access": "read"}, nil)
	assertAPIError(t, resp.StatusCode, bs, http.StatusConflict, "token_identity_mode_required")
	resp, bs = envDoRaw(t, local, http.MethodPost, "/api/v1/tokens",
		map[string]any{"actor": "writer"}, nil)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", bs)

	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	for access, want := range map[string]string{"read": "read", "": "write"} {
		body := map[string]any{"actor": "viewer"}
		if access != "" {
			body["access"] = access
		}
		resp, bs = envDoRaw(t, env, http.MethodPost, "/api/v1/tokens", body, bearer("bootstrap-token"))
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
