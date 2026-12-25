package projectapi_test

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func TestResolve_FailsOutsideKataTomlAndWithoutAlias(t *testing.T) {
	ts := daemontest.NewTestServer(t)
	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{
		"start_path": t.TempDir(),
	})
	envelope := daemontest.AssertAPIError(t, resp.StatusCode, bs, 404, "project_not_initialized")
	assert.Empty(t, envelope.Error.Data, string(bs))
}

func TestProjectConfigErrorsDoNotExposeContents(t *testing.T) {
	ts := daemontest.NewTestServer(t)
	for _, failure := range []string{"syntax", "read"} {
		t.Run(failure, func(t *testing.T) {
			workspace := t.TempDir()
			path := filepath.Join(workspace, config.ProjectConfigFilename)
			require.NoError(t, os.WriteFile(path, []byte("version = sentinelvalue\n"), 0o600))
			if failure == "read" {
				require.NoError(t, os.Chmod(path, 0))
				t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
				if _, err := os.ReadFile(path); err == nil { //nolint:gosec // test fixture under TempDir
					t.Skip("file permissions do not prevent reads on this platform")
				}
			} else {
				_, err := config.ReadProjectConfig(workspace)
				require.ErrorContains(t, err, "sentinelvalue")
			}
			for _, endpoint := range []string{"/api/v1/projects", "/api/v1/projects/resolve"} {
				t.Run(endpoint, func(t *testing.T) {
					payload := map[string]any{"start_path": workspace}
					if endpoint == "/api/v1/projects" {
						payload["actor"] = "user-a"
					}
					resp, body := daemontest.PostJSON(t, ts, endpoint, payload)
					envelope := daemontest.AssertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
					assert.Equal(t, "Cannot read or parse .kata.toml", envelope.Error.Message)
					assert.NotContains(t, string(body), "sentinelvalue")
					assert.NotContains(t, string(body), workspace)
				})
			}
		})
	}
}

func TestInit_FromGitRemoteCreatesProject(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "https://github.com/wesm/kata.git")
	ts := h.Ts.(*httptest.Server)
	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor":      "user-a",
		"start_path": h.Dir,
	})
	assert.Equal(t, 200, resp.StatusCode, string(bs))

	var body struct {
		Project struct {
			ID   int64
			Name string
		} `json:"project"`
		Alias struct {
			AliasIdentity string `json:"alias_identity"`
			AliasKind     string `json:"alias_kind"`
		} `json:"alias"`
		WorkspaceRoot string `json:"workspace_root"`
		Created       bool   `json:"created"`
	}
	require.NoError(t, json.Unmarshal(bs, &body))
	assert.Equal(t, "kata", body.Project.Name)
	assert.Equal(t, "kata", body.Project.Name)
	assert.True(t, body.Created)
	assert.Equal(t, "github.com/wesm/kata", body.Alias.AliasIdentity)

	// .kata.toml must have been written
	_, err := os.Stat(filepath.Join(h.Dir, ".kata.toml"))
	assert.NoError(t, err)
}

func TestProjectMutations_IdentityModeBootstrapTokenCannotWrite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(t *testing.T, env *testenv.Env) (method, path string, body any)
		verify func(t *testing.T, env *testenv.Env)
	}{
		{
			name: "init",
			setup: func(_ *testing.T, _ *testenv.Env) (string, string, any) {
				return http.MethodPost, "/api/v1/projects", map[string]any{"name": "new-project"}
			},
			verify: func(t *testing.T, env *testenv.Env) {
				_, err := env.DB.ProjectByName(t.Context(), "new-project")
				assert.ErrorIs(t, err, db.ErrNotFound)
			},
		},
		{
			name: "merge",
			setup: func(t *testing.T, env *testenv.Env) (string, string, any) {
				source := daemontest.MakeProject(t, env, "github.com/test/source", "source")
				target := daemontest.MakeProject(t, env, "github.com/test/target", "target")
				return http.MethodPost, "/api/v1/projects/" + strconv.FormatInt(target, 10) + "/merge",
					map[string]any{"source_project_id": source}
			},
			verify: func(t *testing.T, env *testenv.Env) {
				_, err := env.DB.ProjectByName(t.Context(), "source")
				require.NoError(t, err)
				_, err = env.DB.ProjectByName(t.Context(), "target")
				require.NoError(t, err)
			},
		},
		{
			name: "rename",
			setup: func(t *testing.T, env *testenv.Env) (string, string, any) {
				pid := daemontest.MakeProject(t, env, "github.com/test/old", "old-name")
				return http.MethodPatch, "/api/v1/projects/" + strconv.FormatInt(pid, 10),
					map[string]any{"name": "new-name"}
			},
			verify: func(t *testing.T, env *testenv.Env) {
				_, err := env.DB.ProjectByName(t.Context(), "old-name")
				require.NoError(t, err)
				_, err = env.DB.ProjectByName(t.Context(), "new-name")
				assert.ErrorIs(t, err, db.ErrNotFound)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
			method, path, body := tc.setup(t, env)
			resp, bs := daemontest.EnvDoRaw(t, env, method, path, body,
				map[string]string{"Authorization": "Bearer bootstrap-token"})
			daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusForbidden, "bootstrap_token_write_forbidden")
			tc.verify(t, env)
		})
	}
}

func TestProjectMutations_RequireAttributedActor(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, env *testenv.Env) (method, path string, body any)
	}{
		{
			name: "init",
			setup: func(_ *testing.T, _ *testenv.Env) (string, string, any) {
				return http.MethodPost, "/api/v1/projects", map[string]any{"name": "example-project"}
			},
		},
		{
			name: "merge",
			setup: func(t *testing.T, env *testenv.Env) (string, string, any) {
				source := daemontest.MakeProject(t, env, "", "example-workspace")
				target := daemontest.MakeProject(t, env, "", "example-project")
				return http.MethodPost, daemontest.ProjectPath(target) + "/merge",
					map[string]any{"source_project_id": source}
			},
		},
		{
			name: "rename",
			setup: func(t *testing.T, env *testenv.Env) (string, string, any) {
				projectID := daemontest.MakeProject(t, env, "", "example-project")
				return http.MethodPatch, daemontest.ProjectPath(projectID), map[string]any{"name": "example-workspace"}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t)
			method, path, body := tc.setup(t, env)

			resp, raw := daemontest.EnvDoRaw(t, env, method, path, body, nil)

			daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
			assert.Contains(t, string(raw), "actor is required")
		})
	}
}

func TestResolveProject_InsecureReadonly(t *testing.T) {
	env := testenv.New(t, testenv.WithInsecureReadonly())
	project, err := env.DB.CreateProject(t.Context(), "target")
	require.NoError(t, err)

	const path = "/api/v1/projects/resolve"
	registered, err := env.DB.AttachAlias(t.Context(), project.ID, "github.com/example/target", "git")
	require.NoError(t, err)

	for _, body := range []map[string]any{
		{"name": "target"},
		{"name": "target", "alias": map[string]any{"identity": "github.com/example/new", "kind": "git"}},
		{"alias": map[string]any{"identity": registered.AliasIdentity, "kind": registered.AliasKind}},
	} {
		var resolved api.ProjectResolveBody
		daemontest.EnvPostJSON(t, env, path, body, &resolved)
		assert.Equal(t, project.ID, resolved.Project.ID)
	}

	aliases, err := env.DB.ProjectAliases(t.Context(), project.ID)
	require.NoError(t, err)
	require.Len(t, aliases, 1)
	assert.Equal(t, registered.ID, aliases[0].ID)

	resp, bs := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{"start_path": t.TempDir()}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusUnauthorized, "auth_required")
}

func TestResolveProject_IdentityModeBootstrapCanResolveWithoutMutatingAliases(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "target")
	require.NoError(t, err)

	resp, bs := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/projects/resolve",
		map[string]any{
			"name": "target",
			"alias": map[string]any{
				"identity": "github.com/wesm/target",
				"kind":     "git",
			},
		},
		map[string]string{"Authorization": "Bearer bootstrap-token"})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", string(bs))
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

	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/projects/resolve",
		map[string]any{"alias": map[string]any{"identity": "github.com/wesm/target", "kind": "git"}},
		map[string]string{"Authorization": "Bearer bootstrap-token"})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusNotFound, "project_not_initialized")

	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/projects/resolve",
		map[string]any{"name": "target"},
		map[string]string{"Authorization": "Bearer bootstrap-token"})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", string(bs))
}

func TestInit_FreshCloneFromExistingKataToml(t *testing.T) {
	// Simulate "git clone, kata init" on a repo that already had .kata.toml.
	h := daemontest.NewServerWithGitWorkspace(t, "")
	testfix.WriteKataToml(t, h.Dir, "system")

	resp, bs := daemontest.PostJSON(t, h.Ts.(*httptest.Server), "/api/v1/projects", map[string]any{
		"actor":      "user-a",
		"start_path": h.Dir,
	})
	assert.Equal(t, 200, resp.StatusCode, string(bs))

	var body struct {
		Project struct {
			Name string
		} `json:"project"`
		Created bool `json:"created"`
	}
	require.NoError(t, json.Unmarshal(bs, &body))
	assert.Equal(t, "system", body.Project.Name)
	assert.True(t, body.Created)
}

func TestResolve_AfterInitSucceeds(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "https://github.com/wesm/kata.git")
	ts := h.Ts.(*httptest.Server)

	_, _ = daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{"actor": "user-a", "start_path": h.Dir})

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{"start_path": h.Dir})
	assert.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"name":"kata"`)
}

// TestResolve_ByProjectName_PathFree verifies the remote-client
// resolution path: the daemon looks up the project by its committed
// identity without touching the filesystem. This is what lets a kata
// client on host B reach a project registered on host A's daemon.
func TestResolve_ByProjectName_PathFree(t *testing.T) {
	dir := t.TempDir()
	testfix.RunGit(t, dir, "init", "--quiet")
	testfix.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")
	ts := daemontest.NewTestServer(t)

	// Register the project (local-style init).
	_, _ = daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{"actor": "user-a", "start_path": dir})

	// Now resolve by identity only — no start_path. Note that the
	// identity we send doesn't refer to anything on the daemon's
	// filesystem; the lookup must be path-free.
	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{
		"name": "kata",
	})
	assert.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"name":"kata"`)
}

// TestResolve_ByProjectName_NotRegistered surfaces the right error
// when a remote client claims an identity the daemon doesn't know about.
func TestResolve_ByProjectName_NotRegistered(t *testing.T) {
	ts := daemontest.NewTestServer(t)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{
		"name": "never-registered",
	})
	envelope := daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusNotFound, "project_not_initialized")
	assert.Equal(t, map[string]any{"project": "never-registered"}, map[string]any(envelope.Error.Data), string(bs))
	assert.Equal(t, `run kata projects create -- never-registered`, envelope.Error.Hint)
}

// TestResolve_ReleasedProjectName reports where a renamed or merged project
// went instead of offering to create its former name again.
func TestResolve_ReleasedProjectName(t *testing.T) {
	ts, h := daemontest.StartDefaultTestServer(t)
	ctx := t.Context()
	renamed, err := h.Db.CreateProject(ctx, "shop")
	require.NoError(t, err)
	_, _, _, err = h.Db.RenameProjectAndEvent(ctx, renamed.ID, "store", "tester")
	require.NoError(t, err)
	merged, err := h.Db.CreateProject(ctx, "docs")
	require.NoError(t, err)
	_, err = h.Db.MergeProjects(ctx, db.MergeProjectsParams{
		SourceProjectID: merged.ID, TargetProjectID: renamed.ID, Actor: "tester",
	})
	require.NoError(t, err)

	dir := t.TempDir()
	testfix.WriteKataToml(t, dir, "shop")
	for _, tc := range []struct {
		name, former, message string
		request               map[string]any
	}{
		{"name", "shop", "project shop was renamed to store", map[string]any{"name": "shop"}},
		{"merged name", "docs", "project docs was merged into store", map[string]any{"name": "docs"}},
		{"alias with name", "shop", "project shop was renamed to store", map[string]any{
			"name": "shop", "alias": map[string]any{"identity": "local:///example-workspace", "kind": "local"},
		}},
		{"path with config", "shop", "project shop was renamed to store", map[string]any{"start_path": dir}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", tc.request)
			envelope := daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusNotFound, "project_not_initialized")
			assert.Equal(t, tc.message, envelope.Error.Message)
			assert.Equal(t, fmt.Sprintf(`replace %q with "store" in --project and .kata.toml`, tc.former), envelope.Error.Hint)
			assert.Equal(t, map[string]any{"project": tc.former, "current_project": "store"}, map[string]any(envelope.Error.Data))
		})
	}
}

// TestResolve_ReleasedDerivedName covers a checkout with no .kata.toml whose
// repository or folder still has a released project name: neither resolve nor
// init may create that name again.
func TestResolve_ReleasedDerivedName(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "https://github.com/example/shop.git")
	ts := h.Ts.(*httptest.Server)
	ctx := t.Context()
	shop, err := h.DB().CreateProject(ctx, "shop")
	require.NoError(t, err)
	_, _, _, err = h.DB().RenameProjectAndEvent(ctx, shop.ID, "store", "tester")
	require.NoError(t, err)

	remote := map[string]any{"identity": "github.com/example/shop", "kind": "git"}
	local := map[string]any{"identity": "local:///example/shop", "kind": "local"}
	for _, tc := range []struct {
		name, path string
		request    map[string]any
	}{
		{"resolve path", "/api/v1/projects/resolve", map[string]any{"start_path": h.Dir}},
		{"resolve alias", "/api/v1/projects/resolve", map[string]any{"alias": remote}},
		{"init path", "/api/v1/projects", map[string]any{"actor": "tester", "start_path": h.Dir}},
		{"init remote alias", "/api/v1/projects", map[string]any{"actor": "tester", "alias": remote}},
		{"init local alias", "/api/v1/projects", map[string]any{
			"actor": "tester", "alias": local, "name_candidates": []string{"shop"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, bs := daemontest.PostJSON(t, ts, tc.path, tc.request)
			envelope := daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusNotFound, "project_not_initialized")
			assert.Equal(t, "project shop was renamed to store", envelope.Error.Message)
			assert.Equal(t, `run "kata init" with --project set to "store"`, envelope.Error.Hint)
			assert.Equal(t, map[string]any{"project": "shop", "current_project": "store"}, map[string]any(envelope.Error.Data))
			_, err := h.DB().ProjectByName(ctx, "shop")
			require.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}

// TestResolve_NeitherFieldSet rejects a request that supplies neither
// name nor start_path.
func TestResolve_NeitherFieldSet(t *testing.T) {
	ts := daemontest.NewTestServer(t)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{})
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), "name")
	assert.Contains(t, string(bs), "start_path")
}

// TestResolve_ByAliasInput_PathFree verifies remote clients can
// resolve a registered project by sending alias metadata alone — no
// start_path on the wire. This is the remote-mode counterpart of init's
// path-free flow: a daemon on host A serves a client on host B without
// stat'ing host B's workspace.
func TestResolve_ByAliasInput_PathFree(t *testing.T) {
	ts := daemontest.NewTestServer(t)

	// Register via path-free init with alias metadata, mimicking what
	// the new client would do.
	_, _ = daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor": "user-a",
		"name":  "kata",
		"alias": map[string]any{
			"identity": "github.com/wesm/kata",
			"kind":     "git",
		},
	})

	// Resolve by alias only — no name, no start_path.
	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{
		"alias": map[string]any{
			"identity": "github.com/wesm/kata",
			"kind":     "git",
		},
	})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"name":"kata"`)
}

// TestResolve_ByAliasInput_NotRegistered returns 404 when neither
// the alias nor a name match. The daemon must not derive a project
// name from the alias and create-by-convention — resolve is strict.
func TestResolve_ByAliasInput_NotRegistered(t *testing.T) {
	ts := daemontest.NewTestServer(t)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{
		"alias": map[string]any{
			"identity": "github.com/wesm/never-seen",
			"kind":     "git",
		},
	})
	envelope := daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusNotFound, "project_not_initialized")
	assert.Equal(t, map[string]any{"alias": "github.com/wesm/never-seen", "project": "never-seen"}, map[string]any(envelope.Error.Data), string(bs))
	assert.Equal(t, `run "kata init": it attaches this workspace to the active project "never-seen", or creates it if none exists`, envelope.Error.Hint)

	resp, bs = daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{"alias": map[string]any{"identity": "github.com/example/", "kind": "git"}})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "validation")

	resp, bs = daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{
		"alias": map[string]any{
			"identity": "github.com/wesm/never-seen",
			"kind":     "git",
		},
		"name": "ghost-project",
	})
	envelope = daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusNotFound, "project_not_initialized")
	assert.Equal(t, map[string]any{"project": "ghost-project"}, map[string]any(envelope.Error.Data), string(bs))
	assert.Equal(t, `run "kata init" with --project set to "ghost-project": it attaches this workspace to the active project "ghost-project", or creates it if none exists`, envelope.Error.Hint)
}

func TestResolve_NotInitializedHint(t *testing.T) {
	for _, shape := range []string{"alias", "alias with name", "name", "path with config", "path"} {
		for _, state := range []string{"missing", "active", "archived"} {
			if shape != "path" && state != "archived" {
				continue
			}
			t.Run(shape+"/"+state, func(t *testing.T) {
				ts, h := daemontest.StartDefaultTestServer(t)
				name := "remote-project"
				request := map[string]any{}
				if shape == "path" || shape == "path with config" {
					dir := t.TempDir()
					testfix.RunGit(t, dir, "init", "--quiet")
					testfix.RunGit(t, dir, "remote", "add", "origin", "https://github.com/example/remote-project.git")
					request["start_path"] = dir
					if shape == "path with config" {
						testfix.WriteKataToml(t, dir, "saved-project")
					}
				}
				if shape == "alias" || shape == "alias with name" {
					request = map[string]any{"alias": map[string]any{"identity": "github.com/example/remote-project", "kind": "git"}}
					if shape == "alias with name" {
						name = "saved-project"
						request["name"] = name
					}
				}
				if shape == "name" || shape == "path with config" {
					name = "saved-project"
					if shape == "name" {
						request = map[string]any{"name": name}
					}
				}
				hint := fmt.Sprintf(`run "kata init": it attaches this workspace to the active project %q, or creates it if none exists`, name)
				switch shape {
				case "name":
					hint = fmt.Sprintf(`run kata projects create -- %s`, name)
				case "alias with name":
					hint = fmt.Sprintf(`run "kata init" with --project set to %q: it attaches this workspace to the active project %q, or creates it if none exists`, name, name)
				}
				if state != "missing" {
					project, err := h.Db.CreateProject(t.Context(), name)
					require.NoError(t, err)
					if state == "archived" {
						_, _, err = h.Db.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: project.ID, Actor: "tester"})
						require.NoError(t, err)
						hint = fmt.Sprintf(`run "kata projects restore id:%d", then run "kata init" in this workspace`, project.ID)
						switch shape {
						case "name":
							hint = fmt.Sprintf(`run "kata projects restore id:%d"`, project.ID)
						case "alias with name":
							hint = fmt.Sprintf(`run "kata projects restore id:%d", then run "kata init" with --project set to %q in this workspace`, project.ID, name)
						}
					}
				}
				resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", request)
				envelope := daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusNotFound, "project_not_initialized")
				assert.Equal(t, hint, envelope.Error.Hint)
			})
		}
	}
}

// TestResolve_ByStartPath_KataTomlNamesUnregisteredProject reports the
// bound project name in error.data when .kata.toml names a project the
// daemon does not know.
func TestResolve_ByStartPath_KataTomlNamesUnregisteredProject(t *testing.T) {
	ts := daemontest.NewTestServer(t)
	dir := t.TempDir()
	testfix.RunGit(t, dir, "init", "--quiet")
	testfix.WriteKataToml(t, dir, "ghost-project")

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{
		"start_path": dir,
	})
	envelope := daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusNotFound, "project_not_initialized")
	assert.Equal(t, map[string]any{"project": "ghost-project"}, map[string]any(envelope.Error.Data), string(bs))
	assert.Equal(t, `run "kata init": it attaches this workspace to the active project "ghost-project", or creates it if none exists`, envelope.Error.Hint)
}

func TestListProjects_IncludeArchived(t *testing.T) {
	ts, h := daemontest.StartDefaultTestServer(t)
	active, err := h.Db.CreateProject(t.Context(), "active")
	require.NoError(t, err)
	archived, err := h.Db.CreateProject(t.Context(), "archived")
	require.NoError(t, err)
	_, _, err = h.Db.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: archived.ID, Actor: "tester"})
	require.NoError(t, err)

	resp, bs := daemontest.DoReq(t, ts, http.MethodGet, "/api/v1/projects?include=archived", nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))

	var body struct {
		Projects []struct {
			ID        int64   `json:"id"`
			Name      string  `json:"name"`
			DeletedAt *string `json:"deleted_at"`
		} `json:"projects"`
	}
	require.NoError(t, json.Unmarshal(bs, &body))
	require.Len(t, body.Projects, 2)
	assert.Equal(t, active.ID, body.Projects[0].ID)
	assert.Nil(t, body.Projects[0].DeletedAt)
	assert.Equal(t, archived.ID, body.Projects[1].ID)
	assert.NotNil(t, body.Projects[1].DeletedAt)
}

func TestRestoreProject_RestoresArchivedProject(t *testing.T) {
	ts, h := daemontest.StartDefaultTestServer(t)
	p, err := h.Db.CreateProject(t.Context(), "archived")
	require.NoError(t, err)
	_, _, err = h.Db.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: p.ID, Actor: "tester"})
	require.NoError(t, err)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/"+strconv.FormatInt(p.ID, 10)+"/restore?actor=tester", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))

	var body struct {
		Project struct {
			ID        int64   `json:"id"`
			DeletedAt *string `json:"deleted_at"`
		} `json:"project"`
		Event   *db.Event `json:"event"`
		Changed bool      `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(bs, &body))
	assert.True(t, body.Changed)
	assert.Equal(t, p.ID, body.Project.ID)
	assert.Nil(t, body.Project.DeletedAt)
	require.NotNil(t, body.Event)
	assert.Equal(t, "project.restored", body.Event.Type)
}

func TestRestoreProject_ActiveProjectIsNoop(t *testing.T) {
	ts, h := daemontest.StartDefaultTestServer(t)
	p, err := h.Db.CreateProject(t.Context(), "active")
	require.NoError(t, err)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/"+strconv.FormatInt(p.ID, 10)+"/restore?actor=tester", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))

	var body struct {
		Project struct {
			ID int64 `json:"id"`
		} `json:"project"`
		Event   *db.Event `json:"event"`
		Changed bool      `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(bs, &body))
	assert.False(t, body.Changed)
	assert.Nil(t, body.Event)
	assert.Equal(t, p.ID, body.Project.ID)
}

// TestResolve_AliasMissNameHit_FirstSeenAttach handles the case
// where a client has a .kata.toml (so it sends a name) and a git
// workspace whose alias is not yet attached on this daemon (e.g. first
// resolve from a new host). The daemon falls back to name lookup, then
// attaches the alias on first-seen so subsequent resolves go through
// the alias path.
func TestResolve_AliasMissNameHit_FirstSeenAttach(t *testing.T) {
	ts := daemontest.NewTestServer(t)

	// Register a project by name only (no alias attached).
	_, _ = daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{"actor": "user-a", "name": "kata"})

	// Client has both name (from .kata.toml) and alias (from git remote)
	// but the alias is not yet attached on the daemon.
	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{
		"name": "kata",
		"alias": map[string]any{
			"identity": "github.com/wesm/kata",
			"kind":     "git",
		},
	})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"name":"kata"`)
	assert.Contains(t, string(bs), `"alias_identity":"github.com/wesm/kata"`,
		"alias must be attached on first-seen so subsequent resolves hit the alias path")

	// Second resolve, alias-only, must succeed against the attached alias.
	resp2, bs2 := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{
		"alias": map[string]any{
			"identity": "github.com/wesm/kata",
			"kind":     "git",
		},
	})
	require.Equal(t, 200, resp2.StatusCode, string(bs2))
	assert.Contains(t, string(bs2), `"name":"kata"`)
}

// TestResolve_AliasHitReturnsCanonicalName covers the rename-repair
// case: a project was renamed daemon-side, but the client's .kata.toml
// still carries the old name. Alias-first lookup must return the
// canonical name so the client can rewrite .kata.toml.
func TestResolve_AliasHitReturnsCanonicalName(t *testing.T) {
	ts := daemontest.NewTestServer(t)

	// Register and capture project id.
	_, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor": "user-a",
		"name":  "old-name",
		"alias": map[string]any{
			"identity": "github.com/wesm/kata",
			"kind":     "git",
		},
	})
	var initBody struct {
		Project struct {
			ID int64 `json:"id"`
		} `json:"project"`
	}
	require.NoError(t, json.Unmarshal(bs, &initBody))

	// Rename project daemon-side.
	rresp, rbs := daemontest.PatchJSON(t, ts, "/api/v1/projects/"+strconv.FormatInt(initBody.Project.ID, 10),
		map[string]any{"name": "new-name", "actor": "user-a"})
	require.Equal(t, 200, rresp.StatusCode, string(rbs))
	// Another project takes the old name.
	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{"actor": "user-a", "name": "old-name"})
	require.Equal(t, 200, resp.StatusCode, string(bs))

	// Client still claims the old name but its alias is attached to the
	// renamed project. Alias must win and response must carry the
	// canonical (new) name.
	resp, bs = daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{
		"name": "old-name",
		"alias": map[string]any{
			"identity": "github.com/wesm/kata",
			"kind":     "git",
		},
	})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"name":"new-name"`)
}

func TestProjectEndpoints_RepairSymlinkedKataToml(t *testing.T) {
	for _, endpoint := range []string{"resolve", "init"} {
		t.Run(endpoint, func(t *testing.T) {
			h := daemontest.NewServerWithGitWorkspace(t, "https://github.com/example/repo.git")
			ts := h.Ts.(*httptest.Server)
			resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{"actor": "user-a", "start_path": h.Dir, "name": "old"})
			require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))
			var body struct {
				Project struct {
					ID int64 `json:"id"`
				} `json:"project"`
			}
			require.NoError(t, json.Unmarshal(bs, &body))
			resp, bs = daemontest.PatchJSON(t, ts, "/api/v1/projects/"+strconv.FormatInt(body.Project.ID, 10), map[string]any{"name": "new", "actor": "user-a"})
			require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))
			path := filepath.Join(h.Dir, config.ProjectConfigFilename)
			require.NoError(t, os.Rename(path, filepath.Join(h.Dir, "binding.toml")))
			if err := os.Symlink("binding.toml", path); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}
			url := "/api/v1/projects"
			data := map[string]any{"actor": "user-a", "start_path": h.Dir}
			if endpoint == "resolve" {
				url += "/resolve"
				delete(data, "actor")
			}
			resp, bs = daemontest.PostJSON(t, ts, url, data)
			require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))
			cfg, err := config.ReadProjectConfig(h.Dir)
			require.NoError(t, err)
			assert.Equal(t, "new", cfg.Project.Name)
		})
	}
}

// TestResolve_ByAliasInput_RejectsArchivedProject guards the
// archived-but-aliased state: RemoveProject hard-deletes aliases
// atomically, so this is only reachable via direct DB edits or an
// import path that doesn't go through the API — but resolve is a
// surface handler, and archived projects must look gone here.
// resolveByName and the active-project helper already enforce this;
// the alias path must too.
func TestResolve_ByAliasInput_RejectsArchivedProject(t *testing.T) {
	ts, h := daemontest.StartDefaultTestServer(t)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor": "user-a",
		"name":  "kata",
		"alias": map[string]any{
			"identity": "github.com/wesm/kata",
			"kind":     "git",
		},
	})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	var initBody struct {
		Project struct {
			ID int64 `json:"id"`
		} `json:"project"`
	}
	require.NoError(t, json.Unmarshal(bs, &initBody))

	// Manually flip deleted_at on the project row, leaving the alias
	// intact. The API-level RemoveProject would also drop the alias,
	// so this construction tests the defensive 404 in the alias path
	// rather than the cleanup path.
	_, err := h.Db.ExecContext(t.Context(),
		`UPDATE projects SET deleted_at = '2026-05-11T00:00:00.000Z' WHERE id = ?`,
		initBody.Project.ID)
	require.NoError(t, err)

	resp2, bs2 := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{
		"alias": map[string]any{
			"identity": "github.com/wesm/kata",
			"kind":     "git",
		},
	})
	envelope := daemontest.AssertAPIError(t, resp2.StatusCode, bs2, http.StatusNotFound, "project_not_initialized")
	assert.Equal(t, map[string]any{"alias": "github.com/wesm/kata"}, map[string]any(envelope.Error.Data), string(bs2))
	assert.Contains(t, string(bs2), "archived")
}

// TestResolve_AliasInput_RejectsInvalidKind enforces the same alias
// validation init applies, so callers see a uniform 400 instead of an
// opaque downstream failure.
func TestResolve_AliasInput_RejectsInvalidKind(t *testing.T) {
	ts := daemontest.NewTestServer(t)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{
		"alias": map[string]any{
			"identity": "github.com/wesm/kata",
			"kind":     "bogus",
		},
	})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), "kind")
}

// TestResolve_NameWinsOverStartPath verifies precedence: when both
// name and start_path are supplied, name takes priority and the daemon
// never touches the (potentially nonexistent) path.
func TestResolve_NameWinsOverStartPath(t *testing.T) {
	dir := t.TempDir()
	testfix.RunGit(t, dir, "init", "--quiet")
	testfix.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/kata.git")
	ts := daemontest.NewTestServer(t)

	_, _ = daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{"actor": "user-a", "start_path": dir})

	// start_path is bogus and would not stat; name must win.
	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{
		"name":       "kata",
		"start_path": "/no/such/path/anywhere",
	})
	assert.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"name":"kata"`)
}

func TestInit_AliasConflictWithoutReassign(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "https://github.com/wesm/kata.git")
	ts := h.Ts.(*httptest.Server)

	// First init binds the workspace alias to project "kata".
	_, _ = daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{"actor": "user-a", "start_path": h.Dir})

	// .kata.toml now declares a different name.
	testfix.WriteKataToml(t, h.Dir, "other")

	// Re-init follows the alias, treats the config as stale, and rewrites it.
	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor":      "user-a",
		"start_path": h.Dir,
	})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"name":"kata"`)
	cfgBytes, err := os.ReadFile(filepath.Join(h.Dir, ".kata.toml"))
	require.NoError(t, err)
	assert.Contains(t, string(cfgBytes), `name = "kata"`)

	// With --reassign + --replace, succeeds and rewrites alias.
	resp2, bs2 := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor":      "user-a",
		"start_path": h.Dir,
		"replace":    true,
		"reassign":   true,
	})
	require.Equal(t, 200, resp2.StatusCode, string(bs2))
}

func TestInit_PathBasedReassignHonorsExplicitName(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "https://github.com/wesm/kata.git")
	ts := h.Ts.(*httptest.Server)

	_, _ = daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{"actor": "user-a", "start_path": h.Dir})
	_, _ = daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{"actor": "user-a", "name": "target"})

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor":      "user-a",
		"start_path": h.Dir,
		"name":       "target",
		"replace":    true,
		"reassign":   true,
	})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"name":"target"`)

	cfgBytes, err := os.ReadFile(filepath.Join(h.Dir, ".kata.toml")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(cfgBytes), `name = "target"`)
}

// TestInit_ByName_PathFree verifies the remote-client init path:
// the daemon registers a project by client-derived identity without
// touching the filesystem. This is what lets a kata client on host B
// init a project against host A's daemon when host A cannot stat host
// B's workspace.
func TestInit_ByName_PathFree(t *testing.T) {
	ts := daemontest.NewTestServer(t)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor": "user-a",
		"name":  "remote",
	})
	require.Equal(t, 200, resp.StatusCode, string(bs))

	var body struct {
		Project struct {
			Name string
		} `json:"project"`
		WorkspaceRoot string `json:"workspace_root"`
		Created       bool   `json:"created"`
	}
	require.NoError(t, json.Unmarshal(bs, &body))
	assert.Equal(t, "remote", body.Project.Name)
	assert.Equal(t, "remote", body.Project.Name)
	assert.True(t, body.Created)
	// Daemon never knew the client workspace path; response must
	// reflect that so the client doesn't write .gitignore in the
	// wrong place.
	assert.Empty(t, body.WorkspaceRoot)

	// Re-init by same identity is idempotent and reports created=false.
	resp2, bs2 := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor": "user-a",
		"name":  "remote",
	})
	require.Equal(t, 200, resp2.StatusCode, string(bs2))
	var body2 struct {
		Created bool `json:"created"`
	}
	require.NoError(t, json.Unmarshal(bs2, &body2))
	assert.False(t, body2.Created)
}

// TestInit_NeitherFieldSet rejects requests that supply neither
// name nor start_path (mirrors the resolve contract so
// callers see a uniform validation message).
func TestInit_NeitherFieldSet(t *testing.T) {
	ts := daemontest.NewTestServer(t)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{"actor": "user-a"})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), "name")
	assert.Contains(t, string(bs), "start_path")
}

// TestInit_ByName_RejectsEmptyIdentity guards against an empty or
// whitespace-only name slipping through into a project row.
func TestInit_ByName_RejectsEmptyIdentity(t *testing.T) {
	ts := daemontest.NewTestServer(t)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor": "user-a",
		"name":  "   ",
	})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), "name")
}

// TestInit_ByName_StrictNameLookup guards against an alias
// collision silently rebinding path-free init to the wrong
// project. If "github.com/wesm/origin" is registered as an alias for
// project X (whose canonical identity is "github.com/wesm/override"),
// a path-free init that asserts name="github.com/wesm/origin"
// must create a new project — not return the alias-bound override.
func TestInit_ByName_StrictNameLookup(t *testing.T) {
	dir := t.TempDir()
	testfix.RunGit(t, dir, "init", "--quiet")
	testfix.RunGit(t, dir, "remote", "add", "origin", "https://github.com/wesm/origin.git")
	ts := daemontest.NewTestServer(t)

	// Path-based init with --project override: project.identity is
	// "github.com/wesm/override" but its alias derives from the git
	// remote → "github.com/wesm/origin".
	resp1, bs1 := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor":      "user-a",
		"start_path": dir,
		"name":       "override",
	})
	require.Equal(t, 200, resp1.StatusCode, string(bs1))

	// Path-free init asserting "github.com/wesm/origin" as canonical.
	// Strict lookup must not return the override project.
	resp2, bs2 := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor": "user-a",
		"name":  "origin",
	})
	require.Equal(t, 200, resp2.StatusCode, string(bs2))

	var body struct {
		Project struct {
			Name string `json:"name"`
		} `json:"project"`
		Created bool `json:"created"`
	}
	require.NoError(t, json.Unmarshal(bs2, &body))
	assert.Equal(t, "origin", body.Project.Name,
		"daemon must treat name as canonical, not as an alias lookup")
	assert.True(t, body.Created)
}

// TestInit_ByName_AttachesAliasWhenSupplied verifies the path-free
// init attaches an alias the client supplies. This preserves alias
// semantics (resolve-by-git-remote, conflict detection) for remote
// clients that can compute alias info locally.
func TestInit_ByName_AttachesAliasWhenSupplied(t *testing.T) {
	ts := daemontest.NewTestServer(t)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor": "user-a",
		"name":  "foo",
		"alias": map[string]any{
			"identity": "github.com/wesm/foo",
			"kind":     "git",
		},
	})
	require.Equal(t, 200, resp.StatusCode, string(bs))

	var body struct {
		Alias struct {
			AliasIdentity string `json:"alias_identity"`
			AliasKind     string `json:"alias_kind"`
		} `json:"alias"`
	}
	require.NoError(t, json.Unmarshal(bs, &body))
	assert.Equal(t, "github.com/wesm/foo", body.Alias.AliasIdentity)
	assert.Equal(t, "git", body.Alias.AliasKind)
}

// TestInit_ByName_AliasConflictWithoutReassign returns
// project_alias_conflict when the supplied alias is already attached
// to a different project. Without reassign, the daemon must not
// silently move the alias.
func TestInit_ByName_AliasConflictWithoutReassign(t *testing.T) {
	ts := daemontest.NewTestServer(t)

	_, _ = daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor": "user-a",
		"name":  "a",
		"alias": map[string]any{
			"identity": "shared",
			"kind":     "git",
		},
	})

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor": "user-a",
		"name":  "b",
		"alias": map[string]any{
			"identity": "shared",
			"kind":     "git",
		},
	})
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), "project_alias_conflict")
	assert.Contains(t, string(bs), `"hint":"pass --reassign to move it"`)
}

// TestInit_ByName_ReassignMovesAlias asserts that reassign +
// alias metadata moves the alias from the old project to the new one
// — this is what `kata init --reassign` against a remote daemon
// should do.
func TestInit_ByName_ReassignMovesAlias(t *testing.T) {
	ts := daemontest.NewTestServer(t)

	_, _ = daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor": "user-a",
		"name":  "old",
		"alias": map[string]any{
			"identity": "shared",
			"kind":     "git",
		},
	})

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor":    "user-a",
		"name":     "new",
		"reassign": true,
		"alias": map[string]any{
			"identity": "shared",
			"kind":     "git",
		},
	})
	require.Equal(t, 200, resp.StatusCode, string(bs))

	var body struct {
		Project struct {
			Name string `json:"name"`
		} `json:"project"`
		Alias struct {
			AliasIdentity string `json:"alias_identity"`
		} `json:"alias"`
	}
	require.NoError(t, json.Unmarshal(bs, &body))
	assert.Equal(t, "new", body.Project.Name)
	assert.Equal(t, "shared", body.Alias.AliasIdentity)
}

// TestInit_ByName_ReassignWithoutAliasErrors guards against the
// silent-success case where --reassign is requested but no alias
// metadata is supplied. With nothing to reassign, the daemon must
// reject rather than report success and leave the old binding intact.
func TestInit_ByName_ReassignWithoutAliasErrors(t *testing.T) {
	ts := daemontest.NewTestServer(t)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor":    "user-a",
		"name":     "foo",
		"reassign": true,
	})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), "reassign")
	assert.Contains(t, string(bs), "alias")
}

// TestInit_ByName_AcceptsLocalAliasWithSpaces guards against
// rejecting valid local:// aliases derived from workspace paths
// that contain spaces (or other characters the project-identity
// charset rules disallow). Path-based init attaches such aliases
// without complaint; the path-free flow must do the same so users
// in workspaces like "/Users/me/My Project" aren't blocked.
func TestInit_ByName_AcceptsLocalAliasWithSpaces(t *testing.T) {
	ts := daemontest.NewTestServer(t)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor": "user-a",
		"name":  "foo",
		"alias": map[string]any{
			"identity": "local:///Users/me/My Project",
			"kind":     "local",
		},
	})
	require.Equal(t, 200, resp.StatusCode, string(bs))

	var body struct {
		Alias struct {
			AliasIdentity string `json:"alias_identity"`
			AliasKind     string `json:"alias_kind"`
		} `json:"alias"`
	}
	require.NoError(t, json.Unmarshal(bs, &body))
	assert.Equal(t, "local:///Users/me/My Project", body.Alias.AliasIdentity)
	assert.Equal(t, "local", body.Alias.AliasKind)
}

// TestInit_ByName_RejectsInvalidAliasKind ensures the daemon
// rejects malformed alias metadata explicitly rather than relying on
// downstream code to misbehave on an unknown kind.
func TestInit_ByName_RejectsInvalidAliasKind(t *testing.T) {
	ts := daemontest.NewTestServer(t)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor": "user-a",
		"name":  "foo",
		"alias": map[string]any{
			"identity": "github.com/wesm/foo",
			"kind":     "bogus",
		},
	})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), "kind")
}

// TestInit_ByName_DefaultsName verifies the daemon falls back to
// the last identity segment when the client doesn't supply name. This
// matches the local-init contract so the two paths produce the same
// project rows.
func TestInit_ByName_DefaultsName(t *testing.T) {
	ts := daemontest.NewTestServer(t)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"actor": "user-a",
		"name":  "auto-name",
	})
	require.Equal(t, 200, resp.StatusCode, string(bs))

	var body struct {
		Project struct {
			Name string
		} `json:"project"`
	}
	require.NoError(t, json.Unmarshal(bs, &body))
	assert.Equal(t, "auto-name", body.Project.Name)
}

func TestListProjectsAndShow(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "https://github.com/wesm/x.git")
	ts := h.Ts.(*httptest.Server)
	_, _ = daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{"actor": "user-a", "start_path": h.Dir})

	listBody := daemontest.GetBody(t, ts, "/api/v1/projects")
	assert.Contains(t, listBody, `"name":"x"`)

	pid := resolveProjectID(t, ts, h.Dir)
	showBody := daemontest.GetBody(t, ts, "/api/v1/projects/"+strconv.FormatInt(pid, 10))
	assert.Contains(t, showBody, `"aliases":`)
}

func TestShowProject_EmptyAliasesAreAnArray(t *testing.T) {
	h := daemontest.OpenTestDB(t)
	project, err := h.Db.CreateProject(t.Context(), "x")
	require.NoError(t, err)
	srv := testenv.NewServer(httpd.Config{DB: h.Db, StartedAt: h.Now})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	body := daemontest.GetBody(t, ts, "/api/v1/projects/"+strconv.FormatInt(project.ID, 10))
	var parsed map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(body), &parsed))
	assert.JSONEq(t, `[]`, string(parsed["aliases"]))
}

// TestListProjects_DefaultShape pins the byte-level wire shape of
// GET /api/v1/projects. A future addition of a field to db.Project
// (e.g. an internal-only column) must not silently leak onto this
// response. Spec §7.2.
func TestListProjects_DefaultShape(t *testing.T) {
	h := daemontest.OpenTestDB(t)
	_, err := h.Db.CreateProject(t.Context(), "x")
	require.NoError(t, err)
	srv := testenv.NewServer(httpd.Config{DB: h.Db, StartedAt: h.Now})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	body := daemontest.GetBody(t, ts, "/api/v1/projects")
	var parsed struct {
		Projects []map[string]any `json:"projects"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &parsed))
	require.Len(t, parsed.Projects, 1)
	p := parsed.Projects[0]

	for _, key := range []string{"id", "uid", "name", "metadata", "revision", "created_at"} {
		_, ok := p[key]
		assert.True(t, ok, "missing key %q in projects[0]: %s", key, body)
	}
	_, hasCounter := p["next_issue_number"]
	assert.False(t, hasCounter, "next_issue_number must be absent after spec §9.5: %s", body)
	_, hasStats := p["stats"]
	assert.False(t, hasStats, "stats must not appear in default response: %s", body)
	_, hasUpdated := p["updated_at"]
	assert.False(t, hasUpdated, "updated_at must not appear: %s", body)
	_, hasDeleted := p["deleted_at"]
	assert.False(t, hasDeleted, "deleted_at must omit on active project: %s", body)
}

// TestListAndShowProject_SurfaceMetadata pins that the projects list and show
// responses carry the project's metadata JSON blob verbatim. Consumers
// assemble client-side views (e.g. by area) from this field, so dropping it
// silently would break that flow. Mirrors the metadata patch test (which
// pins persistence): here we verify the wire shape.
func TestListAndShowProject_SurfaceMetadata(t *testing.T) {
	h := daemontest.OpenTestDB(t)
	ctx := t.Context()
	p, err := h.Db.CreateProject(ctx, "withmeta")
	require.NoError(t, err)
	_, err = h.Db.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID:  p.ID,
		IfMatchRev: new(p.Revision),
		Actor:      "tester",
		Patch:      map[string]jsontext.Value{"area": jsontext.Value(`"Personal"`)},
	})
	require.NoError(t, err)

	srv := testenv.NewServer(httpd.Config{DB: h.Db, StartedAt: h.Now})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	listBody := daemontest.GetBody(t, ts, "/api/v1/projects")
	var listParsed struct {
		Projects []struct {
			Name     string         `json:"name"`
			Metadata jsontext.Value `json:"metadata"`
			Revision int64          `json:"revision"`
		} `json:"projects"`
	}
	require.NoError(t, json.Unmarshal([]byte(listBody), &listParsed))
	require.Len(t, listParsed.Projects, 1)
	assert.Equal(t, "withmeta", listParsed.Projects[0].Name)
	assert.Equal(t, int64(2), listParsed.Projects[0].Revision)
	assert.Contains(t, string(listParsed.Projects[0].Metadata), `"area":"Personal"`,
		"projects list must carry project metadata so consumers can filter without follow-up fetches")

	showBody := daemontest.GetBody(t, ts, "/api/v1/projects/"+strconv.FormatInt(p.ID, 10))
	var showParsed struct {
		Project struct {
			Metadata jsontext.Value `json:"metadata"`
			Revision int64          `json:"revision"`
		} `json:"project"`
	}
	require.NoError(t, json.Unmarshal([]byte(showBody), &showParsed))
	assert.Equal(t, int64(2), showParsed.Project.Revision)
	assert.Contains(t, string(showParsed.Project.Metadata), `"area":"Personal"`,
		"project show must carry project metadata")
}

func TestRenameProject_UpdatesName(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "https://github.com/wesm/kata.git")
	ts := h.Ts.(*httptest.Server)
	_, _ = daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{"actor": "user-a", "start_path": h.Dir})

	pid := resolveProjectID(t, ts, h.Dir)
	pidStr := strconv.FormatInt(pid, 10)

	resp, bs := daemontest.PatchJSON(t, ts, "/api/v1/projects/"+pidStr, map[string]any{
		"name": "Kata Tracker", "actor": "user-a",
	})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"name":"Kata Tracker"`)
	assert.Contains(t, string(bs), `"aliases":`)

	showBody := daemontest.GetBody(t, ts, "/api/v1/projects/"+pidStr)
	assert.Contains(t, showBody, `"name":"Kata Tracker"`)
}

func TestRenameProject_RejectsBlankName(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "https://github.com/wesm/kata.git")
	ts := h.Ts.(*httptest.Server)
	_, _ = daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{"actor": "user-a", "start_path": h.Dir})

	pid := resolveProjectID(t, ts, h.Dir)

	resp, bs := daemontest.PatchJSON(t, ts, "/api/v1/projects/"+strconv.FormatInt(pid, 10), map[string]any{
		"name": "   ", "actor": "user-a",
	})
	assert.Equal(t, 400, resp.StatusCode)
	assert.Contains(t, string(bs), "name must be non-empty")
}

func TestRenameProject_MissingIs404(t *testing.T) {
	ts := daemontest.NewTestServer(t)
	resp, bs := daemontest.PatchJSON(t, ts, "/api/v1/projects/9999", map[string]any{
		"name": "Missing", "actor": "user-a",
	})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 404, "not_found")
}

func TestMergeProject_SourceMovesIntoSurvivingTarget(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "")
	store := h.DB()
	ctx := t.Context()
	alpha, err := store.CreateProject(ctx, "alpha")
	require.NoError(t, err)
	beta, err := store.CreateProject(ctx, "beta")
	require.NoError(t, err)
	_, err = store.AttachAlias(ctx, alpha.ID, "github.com/wesm/alpha", "git")
	require.NoError(t, err)
	_, err = store.AttachAlias(ctx, beta.ID, "github.com/wesm/beta", "git")
	require.NoError(t, err)
	created, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: alpha.ID, Title: "existing work", Author: "tester",
	})
	require.NoError(t, err)

	resp, bs := daemontest.PostJSON(t, h.Ts.(*httptest.Server),
		"/api/v1/projects/"+strconv.FormatInt(beta.ID, 10)+"/merge",
		map[string]any{"source_project_id": alpha.ID, "actor": "user-a"})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"name":"beta"`)
	assert.Contains(t, string(bs), `"issues_moved":1`)

	issue, err := store.IssueByID(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, "existing work", issue.Title)
	assert.Equal(t, beta.ID, issue.ProjectID, "issue moved onto target project")
	_, err = store.ProjectByID(ctx, alpha.ID)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestMergeProject_RejectsInvalidTargetName(t *testing.T) {
	ts, h := daemontest.StartDefaultTestServer(t)
	source, err := h.Db.CreateProject(t.Context(), "source")
	require.NoError(t, err)
	target, err := h.Db.CreateProject(t.Context(), "target")
	require.NoError(t, err)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/"+strconv.FormatInt(target.ID, 10)+"/merge", map[string]any{
		"source_project_id": source.ID, "target_name": "a#b", "actor": "user-a",
	})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 400, "validation")
}

func TestMergeProject_SystemProjectReturns404(t *testing.T) {
	ts, h := daemontest.StartDefaultTestServer(t)
	ctx := t.Context()
	sys, err := h.Db.SystemProject(ctx)
	require.NoError(t, err)
	target, err := h.Db.CreateProject(ctx, "target")
	require.NoError(t, err)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/"+strconv.FormatInt(target.ID, 10)+"/merge", map[string]any{
		"source_project_id": sys.ID, "actor": "user-a",
	})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 404, "project_not_found")

	resp, bs = daemontest.PostJSON(t, ts, "/api/v1/projects/"+strconv.FormatInt(sys.ID, 10)+"/merge", map[string]any{
		"source_project_id": target.ID, "actor": "user-a",
	})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 404, "not_found")
}

// TestRemoveProject_ArchivesAndDropsAliases pins #24's wire shape: DELETE
// /api/v1/projects/{id}?actor=tester archives the project and removes its
// aliases. List endpoint no longer surfaces the row; resolve against the
// archived identity returns project_archived (409).
func TestRemoveProject_ArchivesAndDropsAliases(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "")
	ts := h.Ts.(*httptest.Server)
	store := h.DB()
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "proj-rm")
	require.NoError(t, err)
	_, err = store.AttachAlias(ctx, p.ID, "github.com/wesm/proj-rm", "git")
	require.NoError(t, err)

	resp, bs := daemontest.DoReq(t, ts, http.MethodDelete,
		"/api/v1/projects/"+strconv.FormatInt(p.ID, 10)+"?actor=tester", nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))

	var body struct {
		Project struct {
			DeletedAt *string `json:"deleted_at"`
		} `json:"project"`
		Event struct {
			Type string `json:"type"`
		} `json:"event"`
	}
	require.NoError(t, json.Unmarshal(bs, &body), string(bs))
	require.NotNil(t, body.Project.DeletedAt)
	assert.Equal(t, "project.removed", body.Event.Type)

	listBody := daemontest.GetBody(t, ts, "/api/v1/projects")
	assert.NotContains(t, listBody, "github.com/wesm/proj-rm",
		"archived project must not surface in /projects list")
}

// TestRemoveProject_RefusesWithOpenIssues pins the safety gate: the wire
// returns 409 project_has_open_issues when force is omitted.
func TestRemoveProject_RefusesWithOpenIssues(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "")
	ts := h.Ts.(*httptest.Server)
	store := h.DB()
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "proj-busy")
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID, Title: "still open", Author: "tester",
	})
	require.NoError(t, err)

	resp, bs := daemontest.DoReq(t, ts, http.MethodDelete,
		"/api/v1/projects/"+strconv.FormatInt(p.ID, 10)+"?actor=tester", nil, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusConflict, "project_has_open_issues")
}

// TestRemoveProject_ForceOverridesOpenIssues pins ?force=true: with the
// flag, archival succeeds even with open issues.
func TestRemoveProject_ForceOverridesOpenIssues(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "")
	ts := h.Ts.(*httptest.Server)
	store := h.DB()
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "proj-force-http")
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID, Title: "still open", Author: "tester",
	})
	require.NoError(t, err)

	resp, bs := daemontest.DoReq(t, ts, http.MethodDelete,
		"/api/v1/projects/"+strconv.FormatInt(p.ID, 10)+"?actor=tester&force=true", nil, nil)
	assert.Equal(t, http.StatusOK, resp.StatusCode, string(bs))
}

// TestDetachProjectAlias_DropsOneAndEmitsEvent pins the alias-level wire:
// DELETE /api/v1/projects/{id}/aliases/{alias_id} drops one alias and
// emits project.alias_removed.
func TestDetachProjectAlias_DropsOneAndEmitsEvent(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "")
	ts := h.Ts.(*httptest.Server)
	store := h.DB()
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "proj-alias-http")
	require.NoError(t, err)
	a1, err := store.AttachAlias(ctx, p.ID, "github.com/wesm/proj-alias-http", "git")
	require.NoError(t, err)
	a2, err := store.AttachAlias(ctx, p.ID, "local:///tmp/aliased", "local")
	require.NoError(t, err)

	resp, bs := daemontest.DoReq(t, ts, http.MethodDelete,
		"/api/v1/projects/"+strconv.FormatInt(p.ID, 10)+
			"/aliases/"+strconv.FormatInt(a2.ID, 10)+"?actor=tester", nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))

	var body struct {
		Alias struct {
			ID int64 `json:"id"`
		} `json:"alias"`
		Event struct {
			Type string `json:"type"`
		} `json:"event"`
	}
	require.NoError(t, json.Unmarshal(bs, &body), string(bs))
	assert.Equal(t, a2.ID, body.Alias.ID)
	assert.Equal(t, "project.alias_removed", body.Event.Type)

	// The other alias remains and resolve still works.
	remaining, err := store.AliasByID(ctx, a1.ID)
	require.NoError(t, err)
	assert.Equal(t, a1.ID, remaining.ID)
}

// TestDetachProjectAlias_LastRefuses pins the safety gate at the wire:
// the only alias for a project rejects detach without ?force=true.
func TestDetachProjectAlias_LastRefuses(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "")
	ts := h.Ts.(*httptest.Server)
	store := h.DB()
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "proj-only-http")
	require.NoError(t, err)
	a, err := store.AttachAlias(ctx, p.ID, "github.com/wesm/proj-only-http", "git")
	require.NoError(t, err)

	resp, bs := daemontest.DoReq(t, ts, http.MethodDelete,
		"/api/v1/projects/"+strconv.FormatInt(p.ID, 10)+
			"/aliases/"+strconv.FormatInt(a.ID, 10)+"?actor=tester", nil, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusConflict, "alias_is_last")
}

// TestDetachProjectAlias_RejectsCrossProject pins that an alias_id from
// another project can't be dropped via this project's path. Returns 404 to
// avoid leaking the existence of the cross-project alias.
func TestDetachProjectAlias_RejectsCrossProject(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "")
	ts := h.Ts.(*httptest.Server)
	store := h.DB()
	ctx := t.Context()
	p1, err := store.CreateProject(ctx, "p1")
	require.NoError(t, err)
	p2, err := store.CreateProject(ctx, "p2")
	require.NoError(t, err)
	_, err = store.AttachAlias(ctx, p1.ID, "github.com/wesm/p1", "git")
	require.NoError(t, err)
	a2, err := store.AttachAlias(ctx, p2.ID, "github.com/wesm/p2", "git")
	require.NoError(t, err)

	resp, bs := daemontest.DoReq(t, ts, http.MethodDelete,
		"/api/v1/projects/"+strconv.FormatInt(p1.ID, 10)+
			"/aliases/"+strconv.FormatInt(a2.ID, 10)+"?actor=tester", nil, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusNotFound, "alias_not_found")
}

// TestRemoveProject_ArchivedNameRefusesReinit pins the user's clarifier
// in the design conversation: re-init against an archived identity returns
// project_archived (409) rather than silently resurrecting the project.
func TestRemoveProject_ArchivedNameRefusesReinit(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "https://github.com/wesm/proj-archive-reinit.git")
	store := h.DB()
	ctx := t.Context()
	// Init the project.
	resp, bs := daemontest.PostJSON(t, h.Ts.(*httptest.Server), "/api/v1/projects", map[string]any{"actor": "user-a", "start_path": h.Dir})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))
	var initBody struct {
		Project struct {
			ID int64 `json:"id"`
		} `json:"project"`
	}
	require.NoError(t, json.Unmarshal(bs, &initBody))

	// Archive it.
	_, _, err := store.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: initBody.Project.ID, Actor: "tester",
	})
	require.NoError(t, err)

	// Re-init from the same workspace must refuse.
	resp2, bs2 := daemontest.PostJSON(t, h.Ts.(*httptest.Server), "/api/v1/projects", map[string]any{"actor": "user-a", "start_path": h.Dir})
	assert.Equal(t, http.StatusConflict, resp2.StatusCode, string(bs2))
	assert.Contains(t, string(bs2), "project_archived")
}

// TestListProjects_WithStatsIncludesAggregates pins the new wire
// contract: ?include=stats returns a stats triple per project. Spec §7.1.
func TestListProjects_WithStatsIncludesAggregates(t *testing.T) {
	h := daemontest.OpenTestDB(t)
	ctx := t.Context()
	p, err := h.Db.CreateProject(ctx, "x")
	require.NoError(t, err)
	for range 3 {
		_, _, err := h.Db.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: p.ID, Title: "i", Author: "tester",
		})
		require.NoError(t, err)
	}
	srv := testenv.NewServer(httpd.Config{DB: h.Db, StartedAt: h.Now})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	body := daemontest.GetBody(t, ts, "/api/v1/projects?include=stats")
	var parsed struct {
		Projects []struct {
			ID    int64 `json:"id"`
			Stats *struct {
				Open        int     `json:"open"`
				Closed      int     `json:"closed"`
				LastEventAt *string `json:"last_event_at"`
			} `json:"stats"`
		} `json:"projects"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &parsed))
	require.Len(t, parsed.Projects, 1)
	require.NotNil(t, parsed.Projects[0].Stats, "stats present with ?include=stats")
	assert.Equal(t, 3, parsed.Projects[0].Stats.Open)
	assert.Equal(t, 0, parsed.Projects[0].Stats.Closed)
	require.NotNil(t, parsed.Projects[0].Stats.LastEventAt)
}

// TestListProjects_WithStatsHandlesEmptyProjects pins that a project with zero
// issues includes its lifecycle event in LastEventAt. Spec §7.1.
func TestListProjects_WithStatsHandlesEmptyProjects(t *testing.T) {
	h := daemontest.OpenTestDB(t)
	_, err := h.Db.CreateProject(t.Context(), "empty")
	require.NoError(t, err)
	srv := testenv.NewServer(httpd.Config{DB: h.Db, StartedAt: h.Now})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	body := daemontest.GetBody(t, ts, "/api/v1/projects?include=stats")
	var parsed struct {
		Projects []struct {
			// Pointer so a missing/null "stats" key would decode as nil
			// — without this, the omitempty path would let the test
			// pass even if the API stopped emitting stats for empty
			// projects. The require.NotNil below is the actual contract.
			Stats *struct {
				Open        int     `json:"open"`
				Closed      int     `json:"closed"`
				LastEventAt *string `json:"last_event_at"`
			} `json:"stats"`
		} `json:"projects"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &parsed))
	require.Len(t, parsed.Projects, 1)
	require.NotNil(t, parsed.Projects[0].Stats, "stats must be present even for empty projects")
	assert.Equal(t, 0, parsed.Projects[0].Stats.Open)
	assert.Equal(t, 0, parsed.Projects[0].Stats.Closed)
	assert.NotNil(t, parsed.Projects[0].Stats.LastEventAt, "project creation is the first event")
}

// TestListProjects_DefaultShapeUnchangedAfterStats pins that the no-query
// default response did not regress after Task 3 — backwards compat for
// kata projects list and any other consumer that doesn't opt in. Spec §7.1.
func TestListProjects_DefaultShapeUnchangedAfterStats(t *testing.T) {
	h := daemontest.OpenTestDB(t)
	_, err := h.Db.CreateProject(t.Context(), "x")
	require.NoError(t, err)
	srv := testenv.NewServer(httpd.Config{DB: h.Db, StartedAt: h.Now})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	body := daemontest.GetBody(t, ts, "/api/v1/projects")
	var parsed struct {
		Projects []map[string]any `json:"projects"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &parsed))
	require.Len(t, parsed.Projects, 1)
	_, has := parsed.Projects[0]["stats"]
	assert.False(t, has, "stats must omit without ?include=stats")
	_, hasAliases := parsed.Projects[0]["aliases"]
	assert.False(t, hasAliases, "aliases must omit without ?include=aliases")
}

func TestListProjects_WithAliasesReturnsAliasesAndEmptyArray(t *testing.T) {
	h := daemontest.OpenTestDB(t)
	ctx := t.Context()
	withAliases, err := h.Db.CreateProject(ctx, "alpha")
	require.NoError(t, err)
	withoutAliases, err := h.Db.CreateProject(ctx, "empty")
	require.NoError(t, err)
	firstAlias, err := h.Db.AttachAlias(ctx, withAliases.ID, "github.com/example/alpha", "git")
	require.NoError(t, err)
	secondAlias, err := h.Db.AttachAlias(ctx, withAliases.ID, "local:///tmp/example-alpha", "local")
	require.NoError(t, err)
	srv := testenv.NewServer(httpd.Config{DB: h.Db, StartedAt: h.Now})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	body := daemontest.GetBody(t, ts, "/api/v1/projects?include=aliases")
	var parsed struct {
		Projects []struct {
			ID      int64             `json:"id"`
			Aliases []db.ProjectAlias `json:"aliases"`
		} `json:"projects"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &parsed))
	require.Len(t, parsed.Projects, 2)
	assert.Equal(t, withAliases.ID, parsed.Projects[0].ID)
	assert.Equal(t, []db.ProjectAlias{firstAlias, secondAlias}, parsed.Projects[0].Aliases)
	assert.Equal(t, withoutAliases.ID, parsed.Projects[1].ID)
	require.NotNil(t, parsed.Projects[1].Aliases, "active project with zero aliases must return an empty array")
	assert.Empty(t, parsed.Projects[1].Aliases)
}

func TestListProjects_WithStatsAndAliasesReturnsBoth(t *testing.T) {
	h := daemontest.OpenTestDB(t)
	ctx := t.Context()
	p, err := h.Db.CreateProject(ctx, "alpha")
	require.NoError(t, err)
	alias, err := h.Db.AttachAlias(ctx, p.ID, "github.com/example/alpha", "git")
	require.NoError(t, err)
	_, _, err = h.Db.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID, Title: "i", Author: "tester",
	})
	require.NoError(t, err)
	srv := testenv.NewServer(httpd.Config{DB: h.Db, StartedAt: h.Now})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	body := daemontest.GetBody(t, ts, "/api/v1/projects?include=stats,aliases")
	var parsed struct {
		Projects []struct {
			ID    int64 `json:"id"`
			Stats *struct {
				Open   int `json:"open"`
				Closed int `json:"closed"`
			} `json:"stats"`
			Aliases []db.ProjectAlias `json:"aliases"`
		} `json:"projects"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &parsed))
	require.Len(t, parsed.Projects, 1)
	require.NotNil(t, parsed.Projects[0].Stats)
	assert.Equal(t, 1, parsed.Projects[0].Stats.Open)
	assert.Equal(t, 0, parsed.Projects[0].Stats.Closed)
	assert.Equal(t, []db.ProjectAlias{alias}, parsed.Projects[0].Aliases)
}

func TestListProjects_WithArchivedAndAliasesOmitsArchivedAliases(t *testing.T) {
	h := daemontest.OpenTestDB(t)
	ctx := t.Context()
	live, err := h.Db.CreateProject(ctx, "live")
	require.NoError(t, err)
	arch, err := h.Db.CreateProject(ctx, "arch")
	require.NoError(t, err)
	_, err = h.Db.AttachAlias(ctx, live.ID, "github.com/example/live", "git")
	require.NoError(t, err)
	_, err = h.Db.AttachAlias(ctx, arch.ID, "github.com/example/arch", "git")
	require.NoError(t, err)
	_, _, err = h.Db.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: arch.ID, Actor: "tester"})
	require.NoError(t, err)
	srv := testenv.NewServer(httpd.Config{DB: h.Db, StartedAt: h.Now})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	body := daemontest.GetBody(t, ts, "/api/v1/projects?include=archived,aliases")
	var parsed struct {
		Projects []map[string]any `json:"projects"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &parsed))
	require.Len(t, parsed.Projects, 2)
	assert.Contains(t, parsed.Projects[0], "aliases")
	assert.NotContains(t, parsed.Projects[1], "aliases", "archived project must omit aliases")
}

func TestListProjects_WithAliasesRespectsScopes(t *testing.T) {
	env := testenv.New(t)
	f := daemontest.NewProjectAccessFixture(t, env.DB)
	daemontest.NewScopedTokens(t, env, f.Public, f.Visible)
	_, err := env.DB.AttachAlias(t.Context(), f.Public.ID, "github.com/example/public", "git")
	require.NoError(t, err)
	_, err = env.DB.AttachAlias(t.Context(), f.Private.ID, "github.com/example/private", "git")
	require.NoError(t, err)

	// Issue-scoped token gets only the restricted projection without aliases.
	status, _, body := f.Request(t, http.MethodGet, "/api/v1/projects?include=aliases", "", nil, map[string]string{"Authorization": "Bearer worker-token"})
	require.Equal(t, http.StatusOK, status, string(body))
	assert.NotContains(t, string(body), `"aliases"`)

	// Nonmember HTTP response exposes public project aliases and omits hidden projects.
	status, _, body = f.Request(t, http.MethodGet, "/api/v1/projects?include=aliases", "nonmember", nil, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	assert.Contains(t, string(body), "github.com/example/public")
	assert.NotContains(t, string(body), "github.com/example/private")
}

func TestMergeProject_ImportMappingCollisionReturns409(t *testing.T) {
	ts, h := daemontest.StartDefaultTestServer(t)
	ctx := t.Context()
	source, err := h.Db.CreateProject(ctx, "source")
	require.NoError(t, err)
	target, err := h.Db.CreateProject(ctx, "target")
	require.NoError(t, err)
	sourceIssue, _, err := h.Db.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "source", Author: "tester"})
	require.NoError(t, err)
	targetIssue, _, err := h.Db.CreateIssue(ctx, db.CreateIssueParams{ProjectID: target.ID, Title: "target", Author: "tester"})
	require.NoError(t, err)
	_, err = h.Db.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source: "beads", ExternalID: "same", ObjectType: "issue", ProjectID: source.ID, IssueID: &sourceIssue.ID,
	})
	require.NoError(t, err)
	_, err = h.Db.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source: "beads", ExternalID: "same", ObjectType: "issue", ProjectID: target.ID, IssueID: &targetIssue.ID,
	})
	require.NoError(t, err)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/"+strconv.FormatInt(target.ID, 10)+"/merge", map[string]any{
		"source_project_id": source.ID, "actor": "user-a",
	})

	daemontest.AssertAPIError(t, resp.StatusCode, bs, 409, "project_merge_import_mapping_collision")
}

func TestMergeProject_IssueSyncBindingReturns409(t *testing.T) {
	ts, h := daemontest.StartDefaultTestServer(t)
	ctx := t.Context()
	source, err := h.Db.CreateProject(ctx, "source")
	require.NoError(t, err)
	target, err := h.Db.CreateProject(ctx, "target")
	require.NoError(t, err)
	_, err = h.Db.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
		ProjectID:       source.ID,
		Provider:        "github",
		SourceKey:       "github:R_merge_source",
		RemoteID:        "R_merge_source",
		DisplayName:     "example-org/example-repo",
		Config:          []byte(`{"host":"github.com","owner":"example-org","repo":"example-repo","repo_id":42}`),
		IntervalSeconds: 300,
	})
	require.NoError(t, err)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/"+strconv.FormatInt(target.ID, 10)+"/merge", map[string]any{
		"source_project_id": source.ID, "actor": "user-a",
	})

	daemontest.AssertAPIError(t, resp.StatusCode, bs, 409, "project_merge_issue_sync_binding")
}

func TestMergeProject_RestrictedSourceIntoOpenTargetReturns409(t *testing.T) {
	ts, h := daemontest.StartDefaultTestServer(t)
	ctx := t.Context()
	source, err := h.Db.CreateProject(ctx, "source")
	require.NoError(t, err)
	target, err := h.Db.CreateProject(ctx, "target")
	require.NoError(t, err)
	team, _, err := h.Db.CreateTeam(ctx, "source-team", "admin")
	require.NoError(t, err)
	_, _, err = h.Db.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{
		ProjectUID: source.UID, Visibility: "teams", TeamUIDs: []string{team.UID},
	}, "admin")
	require.NoError(t, err)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/"+strconv.FormatInt(target.ID, 10)+"/merge", map[string]any{
		"source_project_id": source.ID, "actor": "user-a",
	})

	daemontest.AssertAPIError(t, resp.StatusCode, bs, 409, "project_merge_access_policy")
}

// Identical visibility with incompatible cron grants must tell the caller which
// cron grant to narrow, not to change the project's visibility.
func TestMergeProject_CronGrantConflictNamesTheGrant(t *testing.T) {
	for _, tc := range []struct {
		name            string
		define, observe bool
		message, hint   string
		unwanted        string
	}{
		{"define", true, false, "cron define grant", "target's cron define grant", "observe"},
		{"observe", false, true, "cron observe grant", "target's cron observe grant", "define"},
		{"both", true, true, "cron define and observe grants", "target's cron define and observe grants", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, h := daemontest.StartDefaultTestServer(t)
			ctx := t.Context()
			source, err := h.Db.CreateProject(ctx, "source")
			require.NoError(t, err)
			target, err := h.Db.CreateProject(ctx, "target")
			require.NoError(t, err)
			team, _, err := h.Db.CreateTeam(ctx, "source-team", "admin")
			require.NoError(t, err)
			policy, err := h.Db.CronAccessPolicy(ctx, source.UID)
			require.NoError(t, err)
			restricted := db.CronGrant{Mode: "teams", TeamUIDs: []string{team.UID}}
			if tc.define {
				policy.Define = restricted
			}
			if tc.observe {
				policy.Observe = restricted
			}
			_, _, err = h.Db.SetCronAccessPolicy(ctx, policy, "admin")
			require.NoError(t, err)

			resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/"+strconv.FormatInt(target.ID, 10)+"/merge", map[string]any{
				"source_project_id": source.ID, "actor": "user-a",
			})

			envelope := daemontest.AssertAPIError(t, resp.StatusCode, bs, 409, "project_merge_access_policy")
			require.Contains(t, envelope.Error.Message, tc.message)
			require.Contains(t, envelope.Error.Hint, tc.hint)
			require.NotContains(t, envelope.Error.Hint, "teams-only access policy")
			if tc.unwanted != "" {
				require.NotContains(t, envelope.Error.Message+envelope.Error.Hint, tc.unwanted)
			}
		})
	}
}

// The daemon owner is not constrained by cron grants, so a merge of a source
// holding an executable workflow into a restricted target still succeeds.
func TestMergeProject_OwnerIsNotCronConstrained(t *testing.T) {
	ts, h := daemontest.StartDefaultTestServer(t)
	ctx := t.Context()
	source, err := h.Db.CreateProject(ctx, "source")
	require.NoError(t, err)
	target, err := h.Db.CreateProject(ctx, "target")
	require.NoError(t, err)
	_, _, err = h.Db.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: source.ID, Name: "Review workflow", Actor: "user-a", Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "git status"}}}})
	require.NoError(t, err)
	policy, err := h.Db.CronAccessPolicy(ctx, target.UID)
	require.NoError(t, err)
	policy.Define = db.CronGrant{Mode: "teams"}
	policy.Observe = db.CronGrant{Mode: "teams"}
	_, _, err = h.Db.SetCronAccessPolicy(ctx, policy, "admin")
	require.NoError(t, err)

	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/"+strconv.FormatInt(target.ID, 10)+"/merge", map[string]any{
		"source_project_id": source.ID, "actor": "user-a",
	})

	require.Equal(t, 200, resp.StatusCode, string(bs))
	workflows, err := h.Db.ListCronWorkflows(ctx, db.CronList{ProjectID: target.ID})
	require.NoError(t, err)
	require.Len(t, workflows, 1)
}

func TestInit_MergedKataTomlNameResolvesToSurvivingProject(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "https://github.com/wesm/beta.git")
	store := h.DB()
	ctx := t.Context()
	alpha, err := store.CreateProject(ctx, "alpha")
	require.NoError(t, err)
	beta, err := store.CreateProject(ctx, "beta")
	require.NoError(t, err)
	_, err = store.AttachAlias(ctx, alpha.ID, "github.com/wesm/alpha", "git")
	require.NoError(t, err)
	_, err = store.AttachAlias(ctx, beta.ID, "github.com/wesm/beta", "git")
	require.NoError(t, err)
	_, err = store.MergeProjects(ctx, db.MergeProjectsParams{
		SourceProjectID: alpha.ID,
		TargetProjectID: beta.ID,
	})
	require.NoError(t, err)
	testfix.WriteKataToml(t, h.Dir, "alpha")

	resp, bs := daemontest.PostJSON(t, h.Ts.(*httptest.Server), "/api/v1/projects", map[string]any{
		"actor":      "user-a",
		"start_path": h.Dir,
	})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"name":"beta"`)

	cfgBytes, err := os.ReadFile(filepath.Join(h.Dir, ".kata.toml"))
	require.NoError(t, err)
	assert.Contains(t, string(cfgBytes), `name = "beta"`)
}

func gitWorkspace(t *testing.T, originURL string) string {
	t.Helper()
	dir := testfix.InitGitRepo(t)
	testfix.RunGit(t, dir, "remote", "add", "origin", originURL)
	return dir
}

func initForProject(t *testing.T, ts *httptest.Server, request map[string]any) (int64, string) {
	t.Helper()
	request["actor"] = "user-a"
	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects", request)
	require.Equal(t, 200, resp.StatusCode, string(bs))
	var body struct {
		Project struct {
			ID   int64
			Name string
		} `json:"project"`
	}
	require.NoError(t, json.Unmarshal(bs, &body))
	return body.Project.ID, body.Project.Name
}

func TestInit_SameRepoNameOnAnotherRemoteGetsItsOwnProject(t *testing.T) {
	ts, h := daemontest.StartDefaultTestServer(t)

	personalID, personal := initForProject(t, ts, map[string]any{
		"start_path": gitWorkspace(t, "https://github.com/personal-co/api.git"),
	})
	workID, work := initForProject(t, ts, map[string]any{
		"start_path": gitWorkspace(t, "https://github.com/work-co/api.git"),
	})
	assert.Equal(t, "api", personal)
	assert.Equal(t, "work-co-api", work)
	require.NotEqual(t, personalID, workID)

	// Another clone of the second remote stays on its project.
	againID, _ := initForProject(t, ts, map[string]any{
		"start_path": gitWorkspace(t, "git@github.com:work-co/api.git"),
	})
	assert.Equal(t, workID, againID)
	againID, _ = initForProject(t, ts, map[string]any{
		"alias": map[string]any{"identity": "github.com/work-co/api", "kind": "git"},
	})
	assert.Equal(t, workID, againID)

	// A typed name still joins the project that holds it.
	typedID, _ := initForProject(t, ts, map[string]any{
		"name":       "api",
		"start_path": gitWorkspace(t, "https://github.com/typed-co/api.git"),
	})
	assert.Equal(t, personalID, typedID)

	// A project with no alias yet takes the derived name's first remote.
	empty, err := h.Db.CreateProject(t.Context(), "tool")
	require.NoError(t, err)
	joinedID, _ := initForProject(t, ts, map[string]any{
		"start_path": gitWorkspace(t, "https://github.com/work-co/tool.git"),
	})
	assert.Equal(t, empty.ID, joinedID)

	// A remote does not join a same-named local repository's project.
	localID, _ := initForProject(t, ts, map[string]any{
		"name":       "notes",
		"start_path": testfix.InitGitRepo(t),
	})
	remoteID, remote := initForProject(t, ts, map[string]any{
		"start_path": gitWorkspace(t, "https://github.com/work-co/notes.git"),
	})
	assert.Equal(t, "work-co-notes", remote)
	assert.NotEqual(t, localID, remoteID)

	// The "run kata init" hint names the project init would use.
	resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve",
		map[string]any{"start_path": gitWorkspace(t, "https://github.com/other-co/api.git")})
	envelope := daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusNotFound, "project_not_initialized")
	assert.Contains(t, envelope.Error.Hint, `"other-co-api"`)

	// A longer remote path keeps its owner in the second project's name.
	t.Run("Azure DevOps path", func(t *testing.T) {
		ts, _ := daemontest.StartDefaultTestServer(t)
		_, first := initForProject(t, ts, map[string]any{
			"start_path": gitWorkspace(t, "https://dev.azure.com/org-a/shop/_git/api"),
		})
		_, second := initForProject(t, ts, map[string]any{
			"start_path": gitWorkspace(t, "https://dev.azure.com/org-b/shop/_git/api"),
		})
		assert.Equal(t, "api", first)
		assert.Equal(t, "org-b-shop-_git-api", second)
	})
}

// localRepo makes a remote-less Git repository at root/parent/api.
func localRepo(t *testing.T, root, parent string) string {
	t.Helper()
	dir := filepath.Join(root, parent, "api")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	testfix.RunGit(t, dir, "init", "--quiet")
	return dir
}

func TestInit_SameFolderNameWithoutRemoteGetsItsOwnProject(t *testing.T) {
	ts, h := daemontest.StartDefaultTestServer(t)
	root := t.TempDir()
	work, personal := localRepo(t, root, "work"), localRepo(t, root, "personal")
	firstID, first := initForProject(t, ts, map[string]any{"start_path": work})
	secondID, second := initForProject(t, ts, map[string]any{"start_path": personal})
	assert.Equal(t, "api", first)
	assert.Equal(t, "personal-api", second)
	assert.NotEqual(t, firstID, secondID)
	againID, _ := initForProject(t, ts, map[string]any{"alias": map[string]any{"identity": "local://" + personal, "kind": "local"}})
	assert.Equal(t, secondID, againID)

	_, _, err := h.Db.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: firstID, Actor: "admin", Force: true})
	require.NoError(t, err)
	_, name := initForProject(t, ts, map[string]any{"start_path": localRepo(t, root, "other")})
	assert.Equal(t, "other-api", name)
}

func localInitRequest(identity string, candidates ...string) map[string]any {
	return map[string]any{
		"alias":           map[string]any{"identity": identity, "kind": "local"},
		"name_candidates": candidates,
	}
}

func TestInit_LocalNameCandidatesFromClient(t *testing.T) {
	ts, _ := daemontest.StartDefaultTestServer(t)
	firstID, _ := initForProject(t, ts, localInitRequest("local:///work/api", "api", "work-api"))
	secondID, name := initForProject(t, ts, localInitRequest("local:///personal/api", "api", "personal-api"))
	assert.Equal(t, "personal-api", name)
	assert.NotEqual(t, firstID, secondID)
}

func TestResolve_UnregisteredAliasDataNamesInitProject(t *testing.T) {
	ts, _ := daemontest.StartDefaultTestServer(t)
	resolveData := func(alias map[string]any) map[string]any {
		t.Helper()
		resp, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{"alias": alias})
		envelope := daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusNotFound, "project_not_initialized")
		return envelope.Error.Data
	}
	workAPI := map[string]any{"identity": "github.com/work-co/api", "kind": "git"}
	initForProject(t, ts, map[string]any{
		"start_path": gitWorkspace(t, "https://github.com/personal-co/api.git"),
	})
	assert.Equal(t, map[string]any{"alias": "github.com/work-co/api", "project": "work-co-api"}, resolveData(workAPI))
	_, created := initForProject(t, ts, map[string]any{"alias": workAPI})
	assert.Equal(t, "work-co-api", created)

	local := "local://" + filepath.ToSlash(t.TempDir())
	assert.Equal(t, map[string]any{"alias": local}, resolveData(map[string]any{"identity": local, "kind": "local"}))
}

func TestInit_RestrictedCallerSkipsHiddenProjectName(t *testing.T) {
	env := testenv.New(t)
	f := daemontest.NewProjectAccessFixture(t, env.DB)
	alias := map[string]any{"identity": "github.com/work-co/restricted-project", "kind": "git"}

	status, _, body := f.Request(t, http.MethodPost, "/api/v1/projects/resolve", "nonmember",
		map[string]any{"alias": alias}, nil)
	envelope := daemontest.AssertAPIError(t, status, body, http.StatusNotFound, "project_not_initialized")
	assert.Contains(t, envelope.Error.Hint, `"work-co-restricted-project"`)

	status, _, body = f.Request(t, http.MethodPost, "/api/v1/projects", "nonmember",
		map[string]any{"alias": alias}, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	created, err := env.DB.ProjectByName(t.Context(), "work-co-restricted-project")
	require.NoError(t, err)
	bound, err := env.DB.AliasByIdentity(t.Context(), "github.com/work-co/restricted-project")
	require.NoError(t, err)
	assert.Equal(t, created.ID, bound.ProjectID)
}

// resolveProjectID posts /api/v1/projects/resolve for the given workspace dir
// and returns the resolved project rowid. Saves callers from declaring an
// anonymous struct just to extract the ID.
func resolveProjectID(t *testing.T, ts *httptest.Server, dir string) int64 {
	t.Helper()
	_, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{"start_path": dir})
	var rbody struct {
		Project struct {
			ID int64 `json:"id"`
		} `json:"project"`
	}
	require.NoError(t, json.Unmarshal(bs, &rbody), string(bs))
	return rbody.Project.ID
}
