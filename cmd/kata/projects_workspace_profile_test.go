package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
	kitdaemon "go.kenn.io/kit/daemon"
)

func TestProjectsShowWorkspaceLocalProfileIdentity(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		name := "match"
		if mismatch {
			name = "mismatch"
		}
		t.Run(name, func(t *testing.T) {
			env := testenv.New(t)
			project, err := env.DB.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			workspace, catalog := t.TempDir(), t.TempDir()
			testfix.WriteKataToml(t, workspace, project.Name)
			uid := env.DB.InstanceUID()
			pin := uid
			if mismatch {
				pin = "01HZZZZZZZZZZZZZZZZZZZZZ01"
				require.NotEqual(t, uid, pin)
			}
			require.NoError(t, os.WriteFile(filepath.Join(catalog, "config.toml"), []byte(fmt.Sprintf("[[daemon]]\nname = \"work\"\nlocal = true\nhome = %q\ninstance_uid = %q\n", env.Home, pin)), 0600))
			profile, err := config.ResolveLocalProfile(config.CatalogDaemonConfig{Name: "work", Local: true, Home: env.Home, InstanceUID: pin})
			require.NoError(t, err)
			ns, err := daemonruntime.NewNamespaceForHome(env.Home, profile.StorageID)
			require.NoError(t, err)
			require.NoError(t, ns.EnsureDirs())
			_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{PID: os.Getpid(), Address: strings.TrimPrefix(env.URL, "http://"), Network: "tcp"})
			require.NoError(t, err)
			t.Setenv("KATA_HOME", catalog)
			t.Setenv("KATA_SERVER", "")
			t.Setenv("KATA_DAEMON", "")
			t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "1")

			out, err := runCmdOutput(t, nil, "--daemon", "work", "projects", "show", "--workspace", workspace, "--json")
			if mismatch {
				assert.NotContains(t, out, project.UID)
				cliErr := requireCLIError(t, err, ExitDaemonUnavail)
				assert.Equal(t, "wrong_database", cliErr.Code)
				return
			}
			require.NoError(t, err)
			var result struct {
				Project struct {
					UID string `json:"uid"`
				} `json:"project"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &result))
			assert.Equal(t, project.UID, result.Project.UID)
		})
	}
}
