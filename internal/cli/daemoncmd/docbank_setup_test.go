package daemoncmd

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/pathresolve"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/docbank/docbanktest"
)

func setupDocbankEnv(t *testing.T) string {
	t.Helper()
	home := clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	for _, key := range []string{"KATA_DOCBANK_URL", "KATA_DOCBANK_API_KEY_FILE", "KATA_DOCBANK_FOLDER", "KATA_DOCBANK_TRUST_PRIVATE_NETWORK"} {
		t.Setenv(key, "")
	}
	return home
}

func writeDocbankKey(t *testing.T, key string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "docbank.key")
	clitest.WritePrivateCredentialFixture(t, path, key+"\n")
	return path
}

// stubLocalDocbank points setup at an empty Docbank home and replaces how it starts Docbank.
func stubLocalDocbank(t *testing.T, start func(ctx context.Context, home string) error) string {
	t.Helper()
	docbankHome := t.TempDir()
	t.Setenv("DOCBANK_HOME", docbankHome)
	original := localDocbank
	t.Cleanup(func() { localDocbank = original })
	localDocbank = docbank.Local{Start: start}
	return docbankHome
}

func TestDocbankSetupRemote(t *testing.T) {
	home := setupDocbankEnv(t)
	fake := docbanktest.New(t)
	keyFile := writeDocbankKey(t, "test-key")
	path := filepath.Join(home, "config.toml")
	original := "# operator notes stay\nlisten = \"127.0.0.1:7777\"\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))

	out, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "docbank", "setup", "--url", fake.Server.URL, "--key-file", keyFile, "--yes")
	require.NoError(t, err, stderr)

	require.Contains(t, fake.Requests(), "GET /api/v1/path")
	written, err := os.ReadFile(path) // #nosec G304 -- test-owned configuration
	require.NoError(t, err)
	require.Equal(t, original+"\n[docbank]\nurl = \""+fake.Server.URL+"\"\napi_key_file = "+strconv.Quote(keyFile)+"\nfolder = \"/kata\"\n", string(written))
	require.Contains(t, stderr, "can read any file in the Docbank vault at "+fake.Server.URL)
	require.Contains(t, out, fake.Server.URL)
}

// routePlainHTTPToFake sends every plain-HTTP request, whatever its host, to a fake Docbank.
func routePlainHTTPToFake(t *testing.T) *docbanktest.Fake {
	t.Helper()
	fake := docbanktest.New(t)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, strings.TrimPrefix(fake.Server.URL, "http://"))
	}
	previous := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previous; transport.CloseIdleConnections() })
	return fake
}

func TestDocbankSetupPrivateNetworkFlagWritesTrust(t *testing.T) {
	home := setupDocbankEnv(t)
	const docbankURL = "http://192.168.1.5:8080"
	fake := routePlainHTTPToFake(t)
	keyFile := writeDocbankKey(t, "test-key")
	path := filepath.Join(home, "config.toml")

	out, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "docbank", "setup", "--url", docbankURL, "--key-file", keyFile, "--trust-private-network", "--yes", "--json")
	require.NoError(t, err, stderr)

	require.Contains(t, fake.Requests(), "GET /api/v1/path")
	require.Contains(t, out, `"changed":true`)
	written, err := os.ReadFile(path) // #nosec G304 -- test-owned configuration
	require.NoError(t, err)
	require.Equal(t, "[docbank]\nurl = \""+docbankURL+"\"\napi_key_file = "+strconv.Quote(keyFile)+"\nfolder = \"/kata\"\ntrust_private_network = true\n", string(written))
}

func TestDocbankSetupPrivateNetworkWithoutFlagNamesIt(t *testing.T) {
	home := setupDocbankEnv(t)
	fake := routePlainHTTPToFake(t)
	path := filepath.Join(home, "config.toml")

	_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "docbank", "setup", "--url", "http://192.168.1.5:8080", "--key-file", writeDocbankKey(t, "test-key"), "--yes")

	require.ErrorContains(t, err, "--url uses plain HTTP: pass --trust-private-network")
	require.NotContains(t, err.Error(), "trust_private_network", "a hand-written section is refused, so only the flag is named")
	require.Empty(t, fake.Requests())
	_, statErr := os.Stat(path)
	require.True(t, os.IsNotExist(statErr), "nothing is written")
}

func TestDocbankSetupPassesConfigRefusalThroughWhenTrustWouldNotHelp(t *testing.T) {
	const mainText = "docbank.url requires HTTPS except on loopback, or on a trusted private network with docbank.trust_private_network = true"
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "public address without flag", args: []string{"--url", "http://8.8.8.8:8485"}},
		{name: "dot-dot path with flag", args: []string{"--url", "http://192.168.1.5:8080/a/..", "--trust-private-network"}},
		{name: "dot-dot path without flag", args: []string{"--url", "http://127.0.0.1:8485/a/.."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupDocbankEnv(t)
			fake := routePlainHTTPToFake(t)
			args := append([]string{"docbank", "setup", "--key-file", writeDocbankKey(t, "test-key"), "--yes"}, tc.args...)

			_, _, err := clitest.ExecuteRootCapture(t, t.Context(), args...)

			require.EqualError(t, err, mainText)
			require.Empty(t, fake.Requests())
		})
	}
}

func TestDocbankSetupRefusesBeforeWriting(t *testing.T) {
	for _, tc := range []struct {
		name, key, config, env, wantErr string
		extraArgs                       []string
		wantRequest                     bool
	}{
		{name: "rejected key", key: "wrong-key", wantRequest: true, wantErr: "rejected the API key (HTTP 401)"},
		{name: "empty section", key: "test-key", config: "[docbank]\n", wantRequest: true, wantErr: "already sets docbank keys"},
		{name: "different section", key: "test-key", config: "[docbank]\nurl = \"https://docbank.example\"\napi_key_env = \"EXAMPLE_KEY\"\n", wantErr: "already has a different [docbank] section"},
		{name: "trust flag against untrusted section", key: "test-key", config: "[docbank]\nurl = {{URL}}\napi_key_file = {{KEY}}\nfolder = \"/kata\"\n", extraArgs: []string{"--trust-private-network"}, wantErr: "already has a different [docbank] section"},
		{name: "trust-only section", key: "test-key", config: "[docbank]\ntrust_private_network = true\n", extraArgs: []string{"--trust-private-network"}, wantErr: "already has a different [docbank] section"},
		{name: "environment override", key: "test-key", env: "KATA_DOCBANK_FOLDER", wantErr: "unset KATA_DOCBANK_FOLDER"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := setupDocbankEnv(t)
			fake := docbanktest.New(t)
			if tc.env != "" {
				t.Setenv(tc.env, "/elsewhere")
			}
			path := filepath.Join(home, "config.toml")
			keyFile := writeDocbankKey(t, tc.key)
			config := strings.NewReplacer("{{URL}}", strconv.Quote(fake.Server.URL), "{{KEY}}", strconv.Quote(keyFile)).Replace(tc.config)
			original := "# operator notes stay\n" + config
			require.NoError(t, os.WriteFile(path, []byte(original), 0o600))

			args := append([]string{"docbank", "setup", "--url", fake.Server.URL, "--key-file", keyFile, "--yes"}, tc.extraArgs...)
			_, _, err := clitest.ExecuteRootCapture(t, t.Context(), args...)

			require.ErrorContains(t, err, tc.wantErr)
			written, readErr := os.ReadFile(path) // #nosec G304 -- test-owned configuration
			require.NoError(t, readErr)
			require.Equal(t, original, string(written))
			require.Equal(t, tc.wantRequest, len(fake.Requests()) > 0)
		})
	}
}

func TestDocbankSetupRerunChangesNothing(t *testing.T) {
	home := setupDocbankEnv(t)
	fake := docbanktest.New(t)
	keyFile := writeDocbankKey(t, "test-key")
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "docbank", "setup", "--url", fake.Server.URL, "--key-file", keyFile, "--yes")
	require.NoError(t, err, stderr)
	path := filepath.Join(home, "config.toml")
	first, err := os.ReadFile(path) // #nosec G304 -- test-owned configuration
	require.NoError(t, err)

	out, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "docbank", "setup", "--url", fake.Server.URL, "--key-file", keyFile, "--json")
	require.NoError(t, err, stderr)

	require.JSONEq(t, `{"kata_api_version":1,"local":false,"url":"`+fake.Server.URL+`","folder":"/kata","key_file":`+strconv.Quote(keyFile)+`,"changed":false}`, out)
	second, err := os.ReadFile(path) // #nosec G304 -- test-owned configuration
	require.NoError(t, err)
	require.Equal(t, string(first), string(second))
}

func TestDocbankSetupLocal(t *testing.T) {
	setupDocbankEnv(t)
	home := filepath.Join(t.TempDir(), "not-yet-created")
	t.Setenv("KATA_HOME", home)
	docbankHome := stubLocalDocbank(t, func(context.Context, string) error { return errors.New("must not start a running Docbank") })
	fake := docbanktest.New(t)
	fake.Publish(t, docbankHome)

	out, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--agent", "docbank", "setup", "--yes")
	require.NoError(t, err, stderr)

	resolvedDocbankHome, err := pathresolve.EvalSymlinksAllowMissing(docbankHome)
	require.NoError(t, err)
	require.Contains(t, fake.Requests(), "GET /api/v1/path")
	written, err := os.ReadFile(filepath.Join(home, "config.toml")) // #nosec G304 -- test-owned configuration
	require.NoError(t, err)
	require.Equal(t, "[docbank]\nlocal = true\nhome = "+strconv.Quote(resolvedDocbankHome)+"\nfolder = \"/kata\"\n", string(written))
	require.Contains(t, stderr, "can read any file in the Docbank vault at "+resolvedDocbankHome)
	require.Equal(t, "OK docbank-setup local=true home="+cli.AgentValue(resolvedDocbankHome)+" folder=/kata changed=true\n", out)
}

func TestDocbankSetupPinsVaultAcrossEnvironmentChanges(t *testing.T) {
	setupDocbankEnv(t)
	teamHome := stubLocalDocbank(t, func(context.Context, string) error { return errors.New("must not start docbank") })
	privateHome := t.TempDir()
	teamVault := docbanktest.New(t)
	teamVault.Publish(t, teamHome)
	privateVault := docbanktest.New(t)
	privateVault.Publish(t, privateHome)

	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "docbank", "setup", "--yes")
	require.NoError(t, err, stderr)

	// Reload config under a completely different DOCBANK_HOME and build the production client.
	t.Setenv("DOCBANK_HOME", privateHome)
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	before := len(teamVault.Requests())
	prodClient := docbank.New(cfg.Docbank)
	require.NotNil(t, prodClient)
	_, err = prodClient.ResolvePath(t.Context(), "/")
	require.NoError(t, err)
	require.Len(t, teamVault.Requests(), before+1, "reloaded daemon must still use the pinned team vault")
	require.Empty(t, privateVault.Requests(), "reloaded daemon must never fall back to DOCBANK_HOME")
}

func TestDocbankSetupResolvesSymlinkBeforePinning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	home := setupDocbankEnv(t)
	teamHome := t.TempDir()
	privateHome := t.TempDir()
	linkHome := filepath.Join(t.TempDir(), "active-docbank")
	require.NoError(t, os.Symlink(teamHome, linkHome))
	t.Setenv("DOCBANK_HOME", linkHome)
	original := localDocbank
	t.Cleanup(func() { localDocbank = original })
	localDocbank = docbank.Local{Start: func(context.Context, string) error { return errors.New("must not start docbank") }}

	teamVault := docbanktest.New(t)
	teamVault.Publish(t, teamHome)
	privateVault := docbanktest.New(t)
	privateVault.Publish(t, privateHome)

	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "docbank", "setup", "--yes")
	require.NoError(t, err, stderr)

	resolvedTeam, err := pathresolve.EvalSymlinksAllowMissing(teamHome)
	require.NoError(t, err)
	written, err := os.ReadFile(filepath.Join(home, "config.toml")) // #nosec G304 -- test-owned configuration
	require.NoError(t, err)
	require.Contains(t, string(written), "home = "+strconv.Quote(resolvedTeam))
	require.NotContains(t, string(written), linkHome)

	// Retarget the symlink to privateHome; the pinned config must still reach teamVault.
	require.NoError(t, os.Remove(linkHome))
	require.NoError(t, os.Symlink(privateHome, linkHome))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	before := len(teamVault.Requests())
	prodClient := docbank.New(cfg.Docbank)
	require.NotNil(t, prodClient)
	_, err = prodClient.ResolvePath(t.Context(), "/")
	require.NoError(t, err)
	require.Len(t, teamVault.Requests(), before+1)
	require.Empty(t, privateVault.Requests())
}

func TestDocbankSetupLocalRejectsDifferentHomeOrUnpinnedConfig(t *testing.T) {
	for _, tc := range []struct {
		name, config string
	}{
		{"unpinned legacy local", "[docbank]\nlocal = true\nfolder = \"/kata\"\n"},
		{"different pinned home", "[docbank]\nlocal = true\nhome = " + strconv.Quote(filepath.Join(t.TempDir(), "other-vault")) + "\nfolder = \"/kata\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := setupDocbankEnv(t)
			docbankHome := stubLocalDocbank(t, func(context.Context, string) error { return errors.New("must not start docbank") })
			fake := docbanktest.New(t)
			fake.Publish(t, docbankHome)
			path := filepath.Join(home, "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tc.config), 0o600))

			_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "docbank", "setup", "--yes")

			require.ErrorContains(t, err, "already has a different [docbank] section")
			require.Empty(t, fake.Requests())
		})
	}
}

func TestDocbankSetupRejectsRunningDaemonUsingDifferentVault(t *testing.T) {
	home := setupDocbankEnv(t)
	teamHome := stubLocalDocbank(t, func(context.Context, string) error { return errors.New("must not start docbank") })
	resolvedTeam, err := pathresolve.EvalSymlinksAllowMissing(teamHome)
	require.NoError(t, err)
	privateHome := filepath.Join(t.TempDir(), "private-docbank")
	fakeDocbank := docbanktest.New(t)
	fakeDocbank.Publish(t, teamHome)

	// Config already pins teamHome, but a running daemon is still serving privateHome.
	cfgPath := filepath.Join(home, "config.toml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("[docbank]\nlocal = true\nhome = "+strconv.Quote(resolvedTeam)+"\nfolder = \"/kata\"\n"), 0o600))

	// Publish a fake live daemon record in this KATA_HOME reporting privateHome.
	fakeDaemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/ping":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"service":"kata","version":"test","pid":` + strconv.Itoa(os.Getpid()) + `}`))
		case "/api/v1/health":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"schema_version":30,"api_schema_version":"0.146.0","version":"test","uptime":"1s","started_at":"2026-01-01T00:00:00Z","docbank_config":{"configured":true,"state":"local","local_home":` + strconv.Quote(privateHome) + `}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fakeDaemon.Close)

	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	rec := kitdaemon.NewRuntimeRecord("kata", "test", kitdaemon.Endpoint{Network: "tcp", Address: strings.TrimPrefix(fakeDaemon.URL, "http://")})
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(rec)
	require.NoError(t, err)

	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "docbank", "setup", "--yes")

	require.ErrorContains(t, err, privateHome)
	require.ErrorContains(t, err, teamHome)
}

func TestSameDocbankHomeDoesNotCollapseSymlinkParentOrTrimSpaces(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	root := t.TempDir()
	otherParent := t.TempDir()
	otherDir := filepath.Join(otherParent, "nested")
	require.NoError(t, os.MkdirAll(otherDir, 0o700))
	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(otherDir, link))

	teamVault := filepath.Join(root, "vault")
	require.NoError(t, os.MkdirAll(teamVault, 0o700))
	otherVault := filepath.Join(otherParent, "vault")
	require.NoError(t, os.MkdirAll(otherVault, 0o700))

	// link/../vault resolves to otherParent/vault, NOT root/vault, even though filepath.Clean equates them.
	require.False(t, sameDocbankHome(link+"/../vault", teamVault))
	require.True(t, sameDocbankHome(link+"/../vault", otherVault))
	require.False(t, sameDocbankHome(teamVault+" ", teamVault))
}

func TestDocbankSetupFailsWhenRunningDaemonHealthCannotConfirmVault(t *testing.T) {
	for _, tc := range []struct {
		name, health, wantErr string
	}{
		{
			name:    "omits docbank_config",
			health:  `{"ok":true,"schema_version":30,"api_schema_version":"0.146.0","version":"test","uptime":"1s","started_at":"2026-01-01T00:00:00Z"}`,
			wantErr: "health response omitted docbank_config",
		},
		{
			name:    "local without local_home",
			health:  `{"ok":true,"schema_version":30,"api_schema_version":"0.146.0","version":"test","uptime":"1s","started_at":"2026-01-01T00:00:00Z","docbank_config":{"configured":true,"state":"local"}}`,
			wantErr: "did not report its local Docbank vault path",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := setupDocbankEnv(t)
			teamHome := stubLocalDocbank(t, func(context.Context, string) error { return errors.New("must not start docbank") })
			resolvedTeam, err := pathresolve.EvalSymlinksAllowMissing(teamHome)
			require.NoError(t, err)
			fakeDocbank := docbanktest.New(t)
			fakeDocbank.Publish(t, teamHome)

			cfgPath := filepath.Join(home, "config.toml")
			require.NoError(t, os.WriteFile(cfgPath, []byte("[docbank]\nlocal = true\nhome = "+strconv.Quote(resolvedTeam)+"\nfolder = \"/kata\"\n"), 0o600))

			fakeDaemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/ping":
					_, _ = w.Write([]byte(`{"ok":true,"service":"kata","version":"test","pid":` + strconv.Itoa(os.Getpid()) + `}`))
				case "/api/v1/health":
					_, _ = w.Write([]byte(tc.health))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(fakeDaemon.Close)

			ns, err := daemonruntime.NewNamespace()
			require.NoError(t, err)
			rec := kitdaemon.NewRuntimeRecord("kata", "test", kitdaemon.Endpoint{Network: "tcp", Address: strings.TrimPrefix(fakeDaemon.URL, "http://")})
			_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(rec)
			require.NoError(t, err)

			_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "docbank", "setup", "--yes")

			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestDocbankSetupLocalRefusesBeforeWriting(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "docbank cannot start", args: []string{"--yes"}, wantErr: "stub cannot start docbank"},
		{name: "trust flag without url", args: []string{"--trust-private-network", "--yes"}, wantErr: "--trust-private-network goes with --url"},
		{name: "key file without url", args: []string{"--key-file", "/elsewhere", "--yes"}, wantErr: "--key-file goes with --url"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := setupDocbankEnv(t)
			stubLocalDocbank(t, func(context.Context, string) error { return errors.New("stub cannot start docbank") })
			path := filepath.Join(home, "config.toml")
			original := "# operator notes stay\n"
			require.NoError(t, os.WriteFile(path, []byte(original), 0o600))

			_, _, err := clitest.ExecuteRootCapture(t, t.Context(), append([]string{"docbank", "setup"}, tc.args...)...)

			require.ErrorContains(t, err, tc.wantErr)
			written, readErr := os.ReadFile(path) // #nosec G304 -- test-owned configuration
			require.NoError(t, readErr)
			require.Equal(t, original, string(written))
		})
	}
}

func TestDocbankSetupWithoutApprovalStartsNothing(t *testing.T) {
	home := setupDocbankEnv(t)
	clitest.StubIsTTY(t, false)
	started := false
	stubLocalDocbank(t, func(context.Context, string) error { started = true; return nil })
	path := filepath.Join(home, "config.toml")
	original := "# operator notes stay\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))

	_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "docbank", "setup")

	require.ErrorContains(t, err, "no TTY")
	require.False(t, started, "Docbank must not start before the change is approved")
	written, readErr := os.ReadFile(path) // #nosec G304 -- test-owned configuration
	require.NoError(t, readErr)
	require.Equal(t, original, string(written))
}

func TestDocbankSetupReportsMissingKeyFileBeforeAsking(t *testing.T) {
	setupDocbankEnv(t)
	clitest.StubIsTTY(t, false)

	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "docbank", "setup", "--url", "https://docbank.example", "--key-file", filepath.Join(t.TempDir(), "missing.key"))

	require.ErrorContains(t, err, "file is missing")
	require.NotContains(t, err.Error(), "missing.key")
	require.NotContains(t, stderr, "can read any file", "a key file that can't be read fails before the warning and question")
}

func TestDocbankSetupExistingTrustedSection(t *testing.T) {
	home := setupDocbankEnv(t)
	const docbankURL = "http://docbank:8485"
	_ = routePlainHTTPToFake(t)
	keyFile := writeDocbankKey(t, "test-key")
	path := filepath.Join(home, "config.toml")
	original := "[docbank]\nurl = " + strconv.Quote(docbankURL) + "\napi_key_file = " + strconv.Quote(keyFile) + "\nfolder = \"/kata\"\ntrust_private_network = true\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	out, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "docbank", "setup", "--url", docbankURL, "--key-file", keyFile, "--yes")
	require.NoError(t, err, stderr)
	require.Contains(t, out, "already set up")
	written, err := os.ReadFile(path) // #nosec G304 -- test-owned configuration
	require.NoError(t, err)
	require.Equal(t, original, string(written))

	out, stderr, err = clitest.ExecuteRootCapture(t, t.Context(), "docbank", "setup", "--url", docbankURL, "--key-file", keyFile, "--trust-private-network", "--yes")
	require.NoError(t, err, stderr)
	require.Contains(t, out, "already set up")
	written, err = os.ReadFile(path) // #nosec G304 -- test-owned configuration
	require.NoError(t, err)
	require.Equal(t, original, string(written))
}
