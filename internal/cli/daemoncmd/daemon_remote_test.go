package daemoncmd

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
)

func TestDaemonRemoteCatalog(t *testing.T) {
	path := filepath.Join(clitest.SetupKataEnv(t), "config.toml")
	const unrelated = "[tui]\n# keep this setting\nconfirm_quit = false\n"
	require.NoError(t, os.WriteFile(path, []byte(`active_daemon = 'one'
[[daemon]]
name = 'one'
url = 'https://one.example.test'
token_env = 'EXAMPLE_MISSING'
[[daemon]]
name = 'home'
local = true
`+unrelated), 0o600))
	run := func(input string, args ...string) string {
		t.Helper()
		out, stderr, err := clitest.ExecuteRootCaptureWithInput(t.Context(), t, input, append([]string{"daemon", "remote", "--json"}, args...)...)
		require.NoError(t, err, stderr)
		assert.NotContains(t, out+stderr, "example-bearer")
		assert.NotContains(t, out+stderr, "EXAMPLE_MISSING")
		return out
	}
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(path, 0o644)) // #nosec G302 -- simulate a shared file before adding the first secret.
	}
	run(`{"version":1,"name":"two","url":"https://two.example.test","token":"example-bearer"}`, "configure")
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	assert.JSONEq(t, `{"kata_api_version":1,"active_daemon":"one","daemons":[{"name":"one","url":"https://one.example.test","token_source":"token_env","pinned":false},{"name":"two","url":"https://two.example.test","token_source":"token","pinned":false}]}`, run("", "list"))
	run(`{"version":1,"name":"two","url":"https://kata.example.test","credential_provider":["example-helper","--test"],"activate":true}`, "configure")
	cfg, err := config.ReadDaemonCatalogAndAuthPolicy()
	require.NoError(t, err)
	require.Len(t, cfg.Daemons, 3)
	assert.Equal(t, "two", cfg.ActiveDaemon)
	assert.Empty(t, cfg.Daemons[2].Token)
	assert.Equal(t, "https://kata.example.test", cfg.Daemons[2].URL)
	run("", "select", "one")
	cfg, err = config.ReadDaemonCatalogAndAuthPolicy()
	require.NoError(t, err)
	assert.Equal(t, "one", cfg.ActiveDaemon)
	run("", "select", "two")
	run("", "remove", "one")
	assert.JSONEq(t, `{"kata_api_version":1,"active_daemon":"two","daemons":[{"name":"two","url":"https://kata.example.test","token_source":"credential_provider","pinned":false}]}`, run("", "list"))
	run("", "remove", "two")
	assert.JSONEq(t, `{"kata_api_version":1,"active_daemon":"","daemons":[]}`, run("", "list"))
	data, _, err := cli.ReadDaemonConfig(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), unrelated)
	cfg, err = config.ReadDaemonCatalogAndAuthPolicy()
	require.NoError(t, err)
	require.Len(t, cfg.Daemons, 1)
	assert.True(t, cfg.Daemons[0].Local)
	assert.Empty(t, cfg.ActiveDaemon)
}

func TestDaemonRemotePlaintextHostnameRequiresOptIn(t *testing.T) {
	path := filepath.Join(clitest.SetupKataEnv(t), "config.toml")
	const entry = `{"version":1,"name":"team","url":"http://kata.example.test"`
	configure := func(suffix string) error {
		t.Helper()
		_, _, err := clitest.ExecuteRootCaptureWithInput(t.Context(), t, entry+suffix+"}", "daemon", "remote", "configure")
		return err
	}
	require.NoError(t, configure(`,"allow_insecure":true`))
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Len(t, cfg.Daemons, 1)
	assert.Equal(t, "http://kata.example.test", cfg.Daemons[0].URL)
	assert.True(t, cfg.Daemons[0].AllowInsecure)
	original, _, err := cli.ReadDaemonConfig(path)
	require.NoError(t, err)
	for _, suffix := range []string{"", `,"allow_insecure":false`} {
		assert.Equal(t, cli.KindUsage, clitest.RequireCLIError(t, configure(suffix), cli.ExitUsage).Kind)
		data, _, err := cli.ReadDaemonConfig(path)
		require.NoError(t, err)
		assert.Equal(t, original, data)
	}
}

func TestDaemonRemoteInvalidInputDoesNotWrite(t *testing.T) {
	path := filepath.Join(clitest.SetupKataEnv(t), "config.toml")
	const original = "[[daemon]]\nname = 'home'\nlocal = true\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	const start = `{"name":"team","url":"https://kata.example.test","version":1`
	for _, doc := range []string{
		`{}`, start + `,"unknown":true}`, start + `,"name":"other"}`, start + `,"activate":null}`,
		start + `,"allow_insecure":"true"}`, start + `,"allow_insecure":null}`,
		start + `,"credential_provider":[]}`, start + `,"credential_provider":["helper"],"token":"example-bearer"}`,
		start + `,"certificate":""}`, start + `,"certificate":"-----BEGIN PRIVATE KEY-----\nYQ==\n-----END PRIVATE KEY-----"}`,
		start + `,"token_file":"relative"}`, start + `,"token_env":" "}`, start + `}{}`, start + `}` + strings.Repeat(" ", 16<<10),
		`{"name":"team","url":"https://kata.example.test","version":2}`,
		`{"name":"team","url":"https://kata.example.test","version":1.00000000000000001}`,
		start + `,"credential_provider":["helper",null]}`, start + `,"token":"two words"}`,
		`{"name":"team","url":"https://user:example-bearer@kata.example.test","version":1}`,
		`{"name":"team","url":"https://kata.example.test/path","version":1}`,
		`{"name":"team","url":"invalid","version":1}`,
		`{"name":"home","url":"https://kata.example.test","version":1}`,
	} {
		out, stderr, err := clitest.ExecuteRootCaptureWithInput(t.Context(), t, doc, "daemon", "remote", "configure", "--json")
		assert.Equal(t, cli.KindUsage, clitest.RequireCLIError(t, err, cli.ExitUsage).Kind)
		assert.NotContains(t, out+stderr, "example-bearer")
	}
	_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "remote", "remove", "home")
	assert.Equal(t, cli.KindUsage, clitest.RequireCLIError(t, err, cli.ExitUsage).Kind)
	data, _, err := cli.ReadDaemonConfig(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(data))
}

func TestDaemonRemoteIdenticalSettings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix file modes")
	}
	path := filepath.Join(clitest.SetupKataEnv(t), "config.toml")
	for _, tc := range []struct {
		auth string
		mode os.FileMode
	}{
		{`"token":"example-bearer"`, 0o600},
		{`"token_env":"EXAMPLE_TOKEN"`, 0o644},
	} {
		input := `{"version":1,"name":"team","url":"https://kata.example.test",` + tc.auth + `}`
		configure := func() {
			t.Helper()
			_, stderr, err := clitest.ExecuteRootCaptureWithInput(t.Context(), t, input, "daemon", "remote", "configure")
			require.NoError(t, err, stderr)
		}
		configure()
		before, _, err := cli.ReadDaemonConfig(path)
		require.NoError(t, err)
		require.NoError(t, os.Chmod(path, 0o644)) // #nosec G302 -- simulate an existing shared config.
		original, err := os.Stat(path)
		require.NoError(t, err)
		configure()
		after, _, err := cli.ReadDaemonConfig(path)
		require.NoError(t, err)
		assert.Equal(t, before, after)
		current, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, tc.mode, current.Mode().Perm())
		if tc.mode == 0o644 {
			assert.True(t, os.SameFile(original, current), "unchanged public settings should not replace the file")
		}
	}
}

func TestDaemonRemoteProtectsFederationMappings(t *testing.T) {
	const original = `active_daemon = "team"
[[daemon]]
name = "team"
url = "https://kata.example.test"
[[federation.project]]
hub = "team"
spoke_project = "spoke-project"
hub_project = "hub-project"
intent = "collaborate"
credential_provider = ["example-helper"]
`
	for _, tc := range []struct {
		name, input, problem string
	}{
		{"remove", "", "team"},
		{"token", `{"version":1,"name":"team","url":"https://kata.example.test","token":"example-bearer"}`, "credential_provider"},
		{"provider", `{"version":1,"name":"team","url":"https://kata.example.test","credential_provider":["example-other"]}`, "credential_provider"},
		{"plaintext", `{"version":1,"name":"team","url":"http://127.0.0.1:8443"}`, "HTTPS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(clitest.SetupKataEnv(t), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
			_, err := config.ReadDaemonConfig()
			require.NoError(t, err)
			args := []string{"daemon", "remote", "configure", "--json"}
			if tc.input == "" {
				args = []string{"daemon", "remote", "remove", "team", "--json"}
			}
			out, stderr, err := clitest.ExecuteRootCaptureWithInput(t.Context(), t, tc.input, args...)
			data, _, readErr := cli.ReadDaemonConfig(path)
			require.NoError(t, readErr)
			assert.Equal(t, original, string(data))
			message := clitest.RequireCLIError(t, err, cli.ExitUsage).Message
			assert.Contains(t, message, "federation.project")
			assert.Contains(t, message, tc.problem)
			assert.NotContains(t, out+stderr+message, "example-bearer")
		})
	}
}
