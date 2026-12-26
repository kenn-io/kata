package doctorcmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/diagnostics"
)

func doctorFinding(t *testing.T, r diagnostics.Report, id string) diagnostics.Check {
	t.Helper()
	for _, c := range r.Checks {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("missing check %s: %+v", id, r)
	return diagnostics.Check{}
}

func TestDoctorLocalConfiguration(t *testing.T) {
	for _, tc := range []struct{ name, file, content, id, status, detail string }{
		{"missing daemon config", "", "", "config.daemon", "info", ""},
		{"no signing", "", "", "config.federation_signing", "info", ""},
		{"invalid daemon config", "config.toml", "[auth]\ntoken = [secret-token\n", "config.daemon", "fail", ""},
		{"unknown daemon key", "config.toml", "litsen = '127.0.0.1:7777'", "config.daemon", "fail", ""},
		{"ingress without signing", "config.toml", "[federation.ingress]\nenabled = true", "config.daemon", "fail", "federation.ingress requires federation signing configuration"},
		{"signing plain HTTP", "config.toml", "[federation.signing]\nexternal_url = 'http://hub.example'\n[[federation.signing.key]]\nkey_id = 'key-a'\nkey_env = 'TEST_SIGNING_KEY'\nenrollment_id = 1", "config.daemon", "fail", "daemon error"},
		{"untrusted web origin", "config.toml", clitest.UntrustedWebConfig, "config.daemon", "fail", ""},
		{"invalid display config", "config.toml", "[display]\nmarkdown_renderer=['']", "config.daemon", "fail", ""},
		{"invalid create config", "config.toml", "[create]\ndefault_priority=5", "config.daemon", "fail", ""},
		{"invalid search default_status", "config.toml", "[search]\ndefault_status='bogus'", "config.daemon", "fail", ""},
		{"valid agent_hooks config", "config.toml", "[agent_hooks.claude]\ncontract=false", "config.daemon", "ok", ""},
		{"invalid agent_hooks config", "config.toml", "[agent_hooks.claud]\ncontract=false", "config.daemon", "fail", ""},
		{"valid agent_output config", "config.toml", "[agent_output]\nline_width=0\nindex_threshold=4096", "config.daemon", "ok", ""},
		{"agent_output width below minimum", "config.toml", "[agent_output]\nline_width=79", "config.daemon", "fail", ""},
		{"unknown agent_output key", "config.toml", "[agent_output]\nline_wdth=100", "config.daemon", "fail", ""},
		{"unknown hook key", "hooks.toml", "[hooks]\npol_size=2", "config.hooks", "fail", ""},
		{"missing hooks", "", "", "config.hooks", "info", ""},
		{"invalid AgentsView browser URL", "config.toml", "[agentsview]\nurl='https://agentsview.example'\nbrowser_url='not-a-url'", "config.daemon", "fail", ""},
		{"untrusted AgentsView HTTP", "config.toml", "[agentsview]\nurl='http://100.64.0.5'", "config.daemon", "fail", ""},
		{"trusted AgentsView HTTP", "config.toml", "[auth]\ntrust_private_network=true\n[agentsview]\nurl='http://100.64.0.5'", "config.daemon", "ok", ""},
		{"AgentsView missing token file", "config.toml", "[agentsview]\nurl='https://agentsview.example'\ntoken_file='/nonexistent/fixture-token'", "config.daemon", "ok", ""},
		{"AgentsView missing service environment", "config.toml", "[agentsview]\nurl='https://agentsview.example'\ntoken_env='KATA_FIXTURE_MISSING_AV_TOKEN'", "config.daemon", "ok", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, workspace := doctorTestEnv(t)
			t.Setenv("KATA_FIXTURE_MISSING_AV_TOKEN", "")
			if tc.file != "" {
				require.NoError(t, os.WriteFile(filepath.Join(home, tc.file), []byte(tc.content), 0600))
			}
			cli.Flags = cli.GlobalFlags{Workspace: workspace}
			r := collectDoctor(t.Context())
			finding := doctorFinding(t, r, tc.id)
			require.EqualValues(t, tc.status, finding.Status)
			if tc.name == "no signing" {
				require.Equal(t, "Optional hub-side federation request signing is off", finding.Summary)
			}
			if tc.detail == "daemon error" {
				_, err := config.ReadDaemonConfig()
				require.Error(t, err)
				require.Equal(t, []string{err.Error()}, finding.Details)
			} else if tc.detail != "" {
				require.Contains(t, finding.Details, tc.detail)
			} else {
				require.Empty(t, finding.Details)
			}
			data, err := json.Marshal(r)
			require.NoError(t, err)
			require.NotContains(t, string(data), "secret-token")
		})
	}
}

func TestDoctorWorkspaceConfiguration(t *testing.T) {
	for _, tc := range []struct{ name, binding, local, project, status string }{
		{"unbound", "", "", "", "warn"},
		{"explicit project", "", "", "example-project", "ok"},
		{"valid", "version=1\n[project]\nname='example-project'", "", "", "ok"},
		{"unknown ignored key", "version=1\n[project]\nname='example-project'\nnaem='other'", "", "", "warn"},
		{"local invalid", "version=1\n[project]\nname='example-project'", "version=2", "", "fail"},
		{"local unknown", "version=1\n[project]\nname='example-project'", "version=1\n[server]\nurs='https://daemon.example'", "", "warn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, workspace := doctorTestEnv(t)
			for file, data := range map[string]string{".kata.toml": tc.binding, ".kata.local.toml": tc.local} {
				if data != "" {
					require.NoError(t, os.WriteFile(filepath.Join(workspace, file), []byte(data), 0600))
				}
			}
			cli.Flags = cli.GlobalFlags{Workspace: workspace, Project: tc.project}
			r := collectDoctor(t.Context())
			require.EqualValues(t, tc.status, doctorFinding(t, r, "config.workspace").Status)
		})
	}
}

func TestDoctorSelectsTheSameProjectAsOrdinaryCommands(t *testing.T) {
	_, workspace := doctorTestEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"),
		[]byte("version=1\n[project]\nname='base-project'\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.local.toml"),
		[]byte("version=1\n[project]\nname='local-project'\n"), 0600))

	for _, tc := range []struct {
		name, explicitProject, wantProject string
	}{
		{name: "workspace binding wins over local project name", wantProject: "base-project"},
		{name: "explicit selection", explicitProject: "explicit-project", wantProject: "explicit-project"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli.Flags = cli.GlobalFlags{Workspace: workspace, Project: tc.explicitProject}
			var state doctorState
			finding := state.workspaceConfig(t.Context())
			require.EqualValues(t, "ok", finding.Status)
			require.Equal(t, tc.wantProject, state.project)

			ordinary, _, err := cli.BuildResolveRequest(t.Context(), workspace)
			require.NoError(t, err)
			require.Equal(t, tc.wantProject, ordinary["name"], "ordinary commands must resolve the same project")
		})
	}
}

func TestDoctorInvalidWorkspaceDoesNotProbeAnotherTarget(t *testing.T) {
	_, workspace := doctorTestEnv(t)
	cli.Flags = cli.GlobalFlags{Workspace: filepath.Join(workspace, "missing")}
	r := collectDoctor(t.Context())
	require.EqualValues(t, "fail", doctorFinding(t, r, "config.workspace").Status)
	require.EqualValues(t, "info", doctorFinding(t, r, "daemon.connection").Status)
}

func TestDoctorValidatesClosestLocalOverride(t *testing.T) {
	for _, tc := range []struct{ name, root, nested, status string }{
		{"invalid closest override", "version=1", "version=2", "fail"},
		{"unknown closest key", "version=1", "version=1\n[server]\nurs='https://daemon.example'", "warn"},
		{"shadowed invalid override", "version=2", "version=1", "ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, workspace := doctorTestEnv(t)
			nested := filepath.Join(workspace, "component")
			require.NoError(t, os.Mkdir(nested, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version=1\n[project]\nname='example-project'"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.local.toml"), []byte(tc.root), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(nested, ".kata.local.toml"), []byte(tc.nested), 0600))
			cli.Flags = cli.GlobalFlags{Workspace: nested}
			var state doctorState
			finding := state.workspaceConfig(t.Context())
			require.EqualValues(t, tc.status, finding.Status)
			require.Equal(t, "example-project", state.project)
		})
	}
}

func TestDoctorReportsSharedFederationSigningSecret(t *testing.T) {
	home, workspace := doctorTestEnv(t)
	secret := strings.Repeat("k", 64)
	require.NoError(t, os.Chmod(home, 0o700)) //nolint:gosec // G302: the key file rules refuse group-writable folders
	keyFile := filepath.Join(home, "signing.key")
	require.NoError(t, atomicfile.WriteFile(keyFile, []byte(secret), atomicfile.WithPrivate()))
	body := fmt.Sprintf(`[federation.signing]
external_url = "https://hub.example"
[[federation.signing.key]]
key_id = "key-a"
enrollment_id = 1
key_file = %q
[[federation.signing.key]]
key_id = "key-b"
enrollment_id = 2
key_file = %q
`, keyFile, keyFile)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0600))
	cli.Flags = cli.GlobalFlags{Workspace: workspace}
	r := collectDoctor(t.Context())
	finding := doctorFinding(t, r, "config.federation_signing")
	require.EqualValues(t, "fail", finding.Status)
	require.Contains(t, finding.Summary, "key-a")
	require.Contains(t, finding.Summary, "key-b")
}
