package main

import (
	"crypto/ed25519"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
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
	aliases, err := env.DB.ProjectAliases(ctx, p.ID)
	require.NoError(t, err)
	assert.Empty(t, aliases)
	_, err = env.DB.AttachAlias(ctx, p.ID, "example.org/group/repo", "git")
	require.NoError(t, err)
	testfix.WriteKataToml(t, dir, "old-name")
	file := filepath.Join(dir, ".kata.toml")
	before, err := fs.ReadFile(os.DirFS(dir), ".kata.toml")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleHub, HubProjectUID: p.UID, Enabled: true})
	require.NoError(t, err)
	show("root", env.DB.InstanceUID())
	after, err := fs.ReadFile(os.DirFS(dir), ".kata.toml")
	require.NoError(t, err)
	assert.Equal(t, before, after)
	_, err = env.DB.CreateProject(ctx, "old-name")
	require.NoError(t, err)
	out, err := runCmdOutput(t, env, args...)
	require.Error(t, err)
	assert.NotContains(t, out, p.UID)
	require.NoError(t, os.Remove(file))
	show("root", env.DB.InstanceUID())
	assert.NoFileExists(t, file)
}

func TestProjectsShowWorkspaceUnbound(t *testing.T) {
	env := testenv.New(t)
	_, err := runCmdOutput(t, env, "projects", "show", "--workspace", t.TempDir(), "--json")
	assert.Equal(t, "project_not_initialized", requireCLIError(t, err, ExitNotFound).Code)
}

func TestProjectsShowWorkspaceRecordedAuthority(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("test-owner"))
	ctx := t.Context()
	p, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	dir := t.TempDir()
	testfix.WriteKataToml(t, dir, p.Name)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: 7, HubProjectUID: p.UID,
		Actor: "member", Enabled: true, PushEnabled: true, ReplayHorizonEventID: 1,
	})
	require.NoError(t, err)
	args := []string{"projects", "show", "--workspace", dir, "--json"}
	out := requireCmdOutput(t, env, args...)
	assert.Contains(t, out, `"leaf"`)
	assert.NotContains(t, out, "root_authority_uid")
	assert.NotContains(t, out, "daemon.example")
	const root = "00000000000000000000000001"
	const upstream = "00000000000000000000000002"
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, env.DB.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: p.UID, AuthorityUID: root, KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	_, err = env.DB.SetRelayBindingConfig(ctx, p.ID, db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion, BindingUID: "00000000000000000000000003",
		UpstreamInstanceUID: upstream, AuthorityUID: root, HubPath: []string{root, upstream, env.DB.InstanceUID()}, LocalActor: "member", ResetEpoch: 1,
	})
	require.NoError(t, err)
	out = requireCmdOutput(t, env, args...)
	var response struct {
		Project struct {
			UID        string
			Federation struct {
				Authority string `json:"root_authority_uid"`
				Upstream  struct {
					Instance string `json:"instance_uid"`
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out), &response))
	assert.Equal(t, p.UID, response.Project.UID)
	assert.Equal(t, root, response.Project.Federation.Authority)
	assert.Equal(t, upstream, response.Project.Federation.Upstream.Instance)
}

func TestProjectsShowWorkspaceTextAndNameFallback(t *testing.T) {
	env := testenv.New(t)
	p, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	dir := testfix.InitGitRepo(t)
	testfix.RunGit(t, dir, "remote", "add", "origin", "not-a-valid-remote")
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
