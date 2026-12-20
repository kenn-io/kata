package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestProjectsShowWorkspaceReadOnly(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	p, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	dir := testfix.InitGitRepo(t)
	testfix.RunGit(t, dir, "remote", "add", "origin", "git@example.org:group/repo.git")
	testfix.WriteKataToml(t, dir, p.Name)
	subdir := filepath.Join(dir, "src")
	require.NoError(t, os.Mkdir(subdir, 0700))
	args := []string{"projects", "show", "--workspace", subdir, "--json"}
	show := func(role, authority string) {
		t.Helper()
		out := requireCmdOutput(t, env, args...)
		var response struct {
			Project struct {
				UID        string
				Name       string
				Federation struct {
					Role      string
					Authority string `json:"root_authority_uid"`
				}
			}
		}
		require.NoError(t, json.Unmarshal([]byte(out), &response))
		assert.Equal(t, p.UID, response.Project.UID)
		assert.Equal(t, p.Name, response.Project.Name)
		assert.Equal(t, role, response.Project.Federation.Role)
		assert.Equal(t, authority, response.Project.Federation.Authority)
	}
	show("standalone", "")
	_, err = env.DB.AttachAlias(ctx, p.ID, "example.org/group/repo", "git")
	require.NoError(t, err)
	testfix.WriteKataToml(t, dir, "old-name")
	file := filepath.Join(dir, ".kata.toml")
	before, err := fs.ReadFile(os.DirFS(dir), ".kata.toml")
	require.NoError(t, err)
	show("standalone", "")
	after, err := fs.ReadFile(os.DirFS(dir), ".kata.toml")
	require.NoError(t, err)
	assert.Equal(t, before, after)
	require.NoError(t, os.Remove(file))
	show("standalone", "")
}

func TestProjectsShowWorkspaceUnbound(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	_, err := runCmdOutput(t, env, "projects", "show", "--workspace", dir, "--json")
	cliErr := requireCLIError(t, err, ExitNotFound)
	assert.Equal(t, "project_not_initialized", cliErr.Code)
	assert.Contains(t, cliErr.Hint, "kata init --project <name>")
	assert.NotContains(t, cliErr.Hint, "or pass --project")
	_, err = runCmdOutput(t, env, "init", "--workspace", dir, "--project", "example-project", "--json")
	require.NoError(t, err)
	var result struct{ Project struct{ Name string } }
	require.NoError(t, json.Unmarshal([]byte(requireCmdOutput(t, env, "projects", "show", "--workspace", dir, "--json")), &result))
	assert.Equal(t, "example-project", result.Project.Name)
}

func TestProjectsShowWorkspaceRecordedAuthority(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("test-owner"), testenv.WithRequireTokenIdentity())
	ctx := t.Context()
	p, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	dir := t.TempDir()
	testfix.WriteKataToml(t, dir, p.Name)
	testfix.BindTestSpoke(t, env.DB, p)
	args := []string{"projects", "show", "--workspace", dir, "--json"}
	checkState := func(want string) {
		t.Helper()
		var result struct {
			Project struct {
				Federation struct {
					ConnectionState string `json:"connection_state"`
				}
			}
		}
		require.NoError(t, json.Unmarshal([]byte(requireCmdOutput(t, env, args...)), &result))
		assert.Equal(t, want, result.Project.Federation.ConnectionState)
	}
	checkState("unknown")
	binding, err := env.DB.FederationBindingByProject(ctx, p.ID)
	require.NoError(t, err)
	binding.Enabled = false
	_, err = env.DB.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	checkState("paused")
	binding.Enabled = true
	_, err = env.DB.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	require.NoError(t, env.DB.RecordFederationSyncError(ctx, p.ID, errors.New("offline"), time.Now()))
	checkState("offline")
	out := requireCmdOutput(t, env, args...)
	var native struct {
		Project struct {
			Federation struct {
				Role      string
				Authority string `json:"root_authority_uid"`
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out), &native))
	assert.Equal(t, "leaf", native.Project.Federation.Role)
	assert.Empty(t, native.Project.Federation.Authority)
	root, _ := testfix.RecordRelayAuthority(t, env.DB, p, false)
	out = requireCmdOutput(t, env, args...)
	var response struct {
		Project struct {
			UID        string
			Federation struct {
				Authority string `json:"root_authority_uid"`
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out), &response))
	assert.Equal(t, p.UID, response.Project.UID)
	assert.Equal(t, root, response.Project.Federation.Authority)
	for _, role := range []string{"standalone", "root"} {
		sibling, err := env.DB.CreateProject(ctx, role+"-project")
		require.NoError(t, err)
		siblingDir := t.TempDir()
		testfix.WriteKataToml(t, siblingDir, sibling.Name)
		if role == "root" {
			_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: sibling.ID, Role: db.FederationRoleHub, HubProjectUID: sibling.UID, Enabled: true})
			require.NoError(t, err)
		}
		var got struct {
			Project struct {
				UID        string
				Federation struct {
					Role      string
					Authority string `json:"root_authority_uid"`
				}
			}
		}
		require.NoError(t, json.Unmarshal([]byte(requireCmdOutput(t, env, "projects", "show", "--workspace", siblingDir, "--json")), &got))
		assert.Equal(t, sibling.UID, got.Project.UID)
		assert.Equal(t, role, got.Project.Federation.Role)
		expectedRoot := ""
		if role == "root" {
			expectedRoot = env.DB.InstanceUID()
		}
		assert.Equal(t, expectedRoot, got.Project.Federation.Authority)
	}
	team, _, err := env.DB.CreateTeam(ctx, "project-team", "owner")
	require.NoError(t, err)
	_, err = env.DB.SetTeamMembership(ctx, team.UID, "member", true, "owner")
	require.NoError(t, err)
	_, _, err = env.DB.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{ProjectUID: p.UID, Visibility: "teams", TeamUIDs: []string{team.UID}}, "owner")
	require.NoError(t, err)
	_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "member-token", Actor: "member", AdminActor: db.BootstrapActor})
	require.NoError(t, err)
	t.Setenv("KATA_AUTH_TOKEN", "member-token")
	for _, mode := range []string{"--json", "text", "--agent"} {
		t.Run(mode, func(t *testing.T) {
			args := []string{"projects", "show", "--workspace", dir}
			if mode != "text" {
				args = append(args, mode)
			}
			out := requireCmdOutput(t, env, args...)
			assert.Contains(t, out, p.UID)
			assert.NotContains(t, out, root)
			if mode == "--json" {
				var result map[string]any
				require.NoError(t, json.Unmarshal([]byte(out), &result))
				project := result["project"].(map[string]any)
				federation := project["federation"].(map[string]any)
				assert.NotContains(t, federation, "root_authority_uid")
			} else {
				assert.Contains(t, out, "root_authority_uid=unknown")
			}
		})
	}
}

func TestProjectsShowWorkspaceTextAndNameFallback(t *testing.T) {
	env := testenv.New(t)
	p, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	dir := testfix.InitGitRepo(t)
	testfix.RunGit(t, dir, "remote", "add", "origin", "git@example.org:group/unregistered.git")
	testfix.WriteKataToml(t, dir, p.Name)
	for _, mode := range []string{"human", "--agent"} {
		t.Run(mode, func(t *testing.T) {
			args := []string{"projects", "show", "--workspace", dir}
			if mode == "--agent" {
				args = append(args, mode)
			}
			out := requireCmdOutput(t, env, args...)
			assert.Contains(t, out, p.UID)
			assert.Contains(t, out, "standalone")
			assert.Contains(t, out, "unknown")
		})
	}
}

func TestProjectsShowWorkspaceFailsClosedOnAliasDiscoveryError(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	aliasProject, err := env.DB.CreateProject(ctx, "alias-project")
	require.NoError(t, err)
	nameProject, err := env.DB.CreateProject(ctx, "name-project")
	require.NoError(t, err)
	_, err = env.DB.AttachAlias(ctx, aliasProject.ID, "example.org/group/repo", "git")
	require.NoError(t, err)
	dir := testfix.InitGitRepo(t)
	testfix.RunGit(t, dir, "remote", "add", "origin", "git@example.org:group/repo.git")
	testfix.WriteKataToml(t, dir, nameProject.Name)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	original, err := root.ReadFile(".git/config")
	require.NoError(t, err)
	require.NoError(t, root.WriteFile(".git/config", append(original, []byte("\n[broken\n")...), 0600))
	out, err := runCmdOutput(t, env, "projects", "show", "--workspace", dir, "--json")
	_ = requireCLIError(t, err, ExitValidation)
	assert.NotContains(t, out, nameProject.UID)
	body, _, err := buildResolveRequest(ctx, dir)
	require.NoError(t, err)
	assert.Equal(t, nameProject.Name, body["name"])
	require.NoError(t, root.WriteFile(".git/config", original, 0600))
	out, err = runCmdOutput(t, env, "projects", "show", "--workspace", dir, "--json")
	require.Error(t, err)
	assert.NotContains(t, out, nameProject.UID)
}

func TestProjectsShowWorkspaceRejectsMalformedGitAssignment(t *testing.T) {
	env := testenv.New(t)
	p, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	_, err = env.DB.AttachAlias(t.Context(), p.ID, "example.org/group/repo", "git")
	require.NoError(t, err)
	dir := testfix.InitGitRepo(t)
	testfix.RunGit(t, dir, "remote", "add", "origin", "git@example.org:group/repo.git")
	testfix.WriteKataToml(t, dir, p.Name)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	original, err := root.ReadFile(".git/config")
	require.NoError(t, err)
	require.NoError(t, root.WriteFile(".git/config", append(original, []byte("\n[core]\nnot valid = value\n")...), 0600))
	out, err := runCmdOutput(t, env, "projects", "show", "--workspace", dir, "--json")
	_ = requireCLIError(t, err, ExitValidation)
	assert.Empty(t, out)
}

func TestProjectsShowWorkspaceSymlinkSelectsPhysicalRepositoryDaemon(t *testing.T) {
	outer := testenv.New(t)
	inner := testenv.New(t)
	outerProject, err := outer.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	innerProject, err := inner.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	require.NotEqual(t, outerProject.UID, innerProject.UID)
	a, b := testfix.InitGitRepo(t), testfix.InitGitRepo(t)
	testfix.WriteKataToml(t, b, innerProject.Name)
	subdir := filepath.Join(b, "src")
	require.NoError(t, os.Mkdir(subdir, 0700))
	link := filepath.Join(a, "link")
	require.NoError(t, os.Symlink(subdir, link))
	for dir, endpoint := range map[string]string{a: outer.URL, b: inner.URL} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.local.toml"), []byte(fmt.Sprintf("version = 1\n[server]\nurl = %q\n", endpoint)), 0600))
	}
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_DAEMON", "")
	out, err := runCmdOutput(t, nil, "projects", "show", "--workspace", link, "--json")
	require.NoError(t, err)
	assert.Contains(t, out, innerProject.UID)
	assert.NotContains(t, out, outerProject.UID)
}

func TestProjectsShowWorkspaceRejectsWhitespaceAlias(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows normalizes trailing spaces in directory names")
	}
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	parent := t.TempDir()
	first := filepath.Join(parent, "repo")
	second := filepath.Join(parent, "repo ")
	for _, dir := range []string{first, second} {
		require.NoError(t, os.Mkdir(dir, 0700))
		testfix.RunGit(t, dir, "init", "--quiet")
	}
	_, err = env.DB.AttachAlias(t.Context(), project.ID, "local://"+first, "local")
	require.NoError(t, err)
	out := requireCmdOutput(t, env, "projects", "show", "--workspace", first, "--json")
	assert.Contains(t, out, project.UID)
	out, err = runCmdOutput(t, env, "projects", "show", "--workspace", second, "--json")
	_ = requireCLIError(t, err, ExitValidation)
	assert.NotContains(t, out, project.UID)
}

func TestProjectsShowWorkspaceDoesNotRecordTelemetryTarget(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	dir := t.TempDir()
	testfix.WriteKataToml(t, dir, project.Name)
	t.Setenv("KATA_SERVER", env.URL)
	out := requireCmdOutput(t, nil, "projects", "show", "--workspace", dir, "--json")
	assert.Contains(t, out, project.UID)
	assert.Nil(t, cliUseTarget.Load())
}

func TestProjectsShowWorkspaceStoppedDaemonReadOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("KATA_HOME", filepath.Join(home, "kata"))
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_DAEMON", "")
	_, err := runCmdOutput(t, nil, "projects", "show", "--workspace", filepath.Join(home, "missing"), "--json")
	_ = requireCLIError(t, err, ExitValidation)
	_, err = runCmdOutput(t, nil, "projects", "show", "--workspace", home, "--json")
	_ = requireCLIError(t, err, ExitDaemonUnavail)
	_, err = os.Stat(filepath.Join(home, "kata"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestWorkspaceRejectsAmbiguousRemotes(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(map[bool]string{false: "config", true: "git"}[fallback], func(t *testing.T) {
			resetFlags(t)
			dir := testfix.InitGitRepo(t)
			testfix.RunGit(t, dir, "remote", "add", "fork", "https://example.org/group/fork.git")
			testfix.RunGit(t, dir, "remote", "add", "upstream", "https://example.org/group/upstream.git")
			if fallback {
				testfix.RunGit(t, dir, "config", "url.https://example.org/.insteadOf", "example:")
			}
			body, _, err := buildResolveRequest(t.Context(), dir)
			require.NoError(t, err)
			require.NotNil(t, body["alias"])
			disc, err := config.DiscoverPaths(dir)
			require.NoError(t, err)
			_, _, err = resolveRequestFromPaths(t.Context(), dir, disc, true)
			require.ErrorContains(t, err, "multiple")
			testfix.RunGit(t, dir, "remote", "add", "origin", "https://example.org/group/origin.git")
			_, _, err = resolveRequestFromPaths(t.Context(), dir, disc, true)
			require.NoError(t, err)
			testfix.RunGit(t, dir, "remote", "remove", "origin")
			testfix.RunGit(t, dir, "remote", "remove", "fork")
			_, _, err = resolveRequestFromPaths(t.Context(), dir, disc, true)
			require.NoError(t, err)
			testfix.RunGit(t, dir, "remote", "remove", "upstream")
			_, _, err = resolveRequestFromPaths(t.Context(), dir, disc, true)
			require.NoError(t, err)
		})
	}
}

func TestWorkspaceRejectsUnknownConnectionState(t *testing.T) {
	assertInvalidWorkspaceResponse(t, `{"project":{"id":1,"name":"example","uid":"project-uid","federation":{"role":"leaf","connection_state":"future_state","root_authority_uid":"root-uid"}}}`)
}

func TestWorkspaceRejectsUnknownCatalogStatus(t *testing.T) {
	assertInvalidWorkspaceResponse(t, `{"project":{"id":1,"name":"example","uid":"project-uid","federation":{"role":"leaf","connection_state":"connected","root_authority_uid":"root-uid","upstream":{"catalog":{"status":"future_status"}}}}}`)
}

func assertInvalidWorkspaceResponse(t *testing.T, body string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	api, err := kataclient.NewWithHTTPClient(srv.URL, srv.Client())
	require.NoError(t, err)
	for _, mode := range []string{"human", "json", "agent"} {
		t.Run(mode, func(t *testing.T) {
			resetFlags(t)
			flags.Mode = map[string]outputMode{"human": outputHuman, "json": outputJSON, "agent": outputAgent}[mode]
			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&out)
			cmd.SetContext(t.Context())
			err := readWorkspaceProject(cmd, api, map[string]any{})
			require.Error(t, err)
			assert.Empty(t, out.String())
		})
	}
}

func TestProjectsShowWorkspaceRelayRole(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("test-owner"), testenv.WithRequireTokenIdentity())
	p, err := env.DB.CreateProject(t.Context(), "relay-project")
	require.NoError(t, err)
	dir := t.TempDir()
	testfix.WriteKataToml(t, dir, p.Name)
	testfix.BindTestSpoke(t, env.DB, p)
	root, upstream := testfix.RecordRelayAuthority(t, env.DB, p, true)
	var result struct {
		Project struct {
			UID        string
			Federation struct {
				Role     string
				Root     string `json:"root_authority_uid"`
				Upstream struct {
					InstanceUID string `json:"instance_uid"`
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(requireCmdOutput(t, env, "projects", "show", "--workspace", dir, "--json")), &result))
	require.Equal(t, p.UID, result.Project.UID)
	require.Equal(t, "relay", result.Project.Federation.Role)
	require.Equal(t, root, result.Project.Federation.Root)
	require.Equal(t, upstream, result.Project.Federation.Upstream.InstanceUID)
	require.NotEqual(t, root, upstream)
}
