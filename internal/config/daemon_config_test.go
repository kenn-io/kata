package config_test

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
)

func TestReadDaemonMCPStartupSections(t *testing.T) {
	for _, tt := range []struct {
		name, content string
		want          []string
	}{
		{name: "default"},
		{name: "empty", content: "[mcp]\nstartup_sections = []\n", want: []string{}},
		{name: "configured", content: "[mcp]\nstartup_sections = ['issue_discovery', 'docs']\n", want: []string{"issue_discovery", "docs"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			t.Setenv("KATA_MCP_STARTUP_SECTIONS", "")
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tt.content), 0o600))
			cfg, err := config.ReadDaemonConfig()
			require.NoError(t, err)
			if len(tt.want) == 0 {
				require.Empty(t, cfg.MCP.StartupSections)
			} else {
				require.Equal(t, tt.want, cfg.MCP.StartupSections)
			}
		})
	}
}

func TestReadDaemonConfigNormalizesConnectors(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	absoluteCommand := filepath.Join(t.TempDir(), "example-connector-connector")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf(`
[[connector]]
id = " Example-Connector "
command = %q
args = ["--quiet"]
timeout_seconds = 5

[connector.env]
TOKEN = "CONNECTOR_TOKEN"

[connector.settings]
enabled = true
`, absoluteCommand)), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Len(t, cfg.Connectors, 1)
	assert.Equal(t, "example-connector", cfg.Connectors[0].ID)
}

func TestReadDisplayConfigPreservesRendererArgv(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[display]
markdown_renderer = ["renderer", "--style", "dark theme", "-"]
`), 0o600))

	got, err := config.ReadDisplayConfig()
	require.NoError(t, err)
	assert.Equal(t, []string{"renderer", "--style", "dark theme", "-"}, got.MarkdownRenderer)
}

func TestReadDisplayConfigRejectsEmptyExecutable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[display]
markdown_renderer = [""]
`), 0o600))

	_, err := config.ReadDisplayConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "display.markdown_renderer executable must not be empty")
}

func TestReadDisplayConfigRejectsUnknownDisplayKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[display]
markdown_renderer = ["renderer"]
future_option = true
`), 0o600))

	_, err := config.ReadDisplayConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "display.future_option")
}

func TestReadTUIConfig(t *testing.T) {
	for _, tc := range []struct {
		name, content, wantError string
		want                     config.TUIConfig
	}{
		{name: "absent file"},
		{name: "unknown tui key", content: "[tui]\nfuture_option = true\n", wantError: "tui.future_option"},
		{name: "unrelated invalid web config", content: "[tui]\nmouse = true\n[web]\npublic_origin = \"http://daemon.example\"\n", want: config.TUIConfig{Mouse: true}},
		{name: "positive limit", content: "[tui]\nlimit = 5000\n", want: config.TUIConfig{Limit: new(5000)}},
		{name: "unlimited", content: "[tui]\nlimit = 0\n", want: config.TUIConfig{Limit: new(0)}},
		{name: "negative limit", content: "[tui]\nlimit = -1\n", wantError: "tui.limit must be non-negative"},
		{name: "overflowing limit", content: fmt.Sprintf("[tui]\nlimit = %d\n", math.MaxInt-1), wantError: "tui.limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
			if tc.content != "" {
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.content), 0o600))
			}
			got, err := config.ReadTUIConfig()
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func clearEmbeddingEnv(t *testing.T) {
	t.Helper()
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
	for _, key := range config.SearchEmbeddingsEnvNames {
		t.Setenv(key, "")
	}
}

func TestReadSearchConfig(t *testing.T) {
	for _, tc := range []struct {
		name, content, wantError string
		wantAPISource            string
		env                      map[string]string
		want                     config.SearchConfig
	}{
		{name: "absent file"},
		{
			name:      "off rejects invalid environment",
			content:   "[search.embeddings]\noff = true\nlocal = true\n",
			env:       map[string]string{"KATA_SEARCH_EMBEDDINGS_DIMS": "invalid", "KATA_SEARCH_EMBEDDINGS_BASE_URL": "https://embedding.example/v1"},
			wantError: "KATA_SEARCH_EMBEDDINGS_DIMS",
		},
		{name: "unknown search key", content: "[search]\nfuture_option = true\n", wantError: "search.future_option"},
		{
			name:          "vertex environment",
			env:           map[string]string{"KATA_SEARCH_EMBEDDINGS_API": " vertex ", "KATA_SEARCH_EMBEDDINGS_BASE_URL": "https://example.com/publishers/google/models", "KATA_SEARCH_EMBEDDINGS_MODEL": "gemini-embedding-001"},
			want:          config.SearchConfig{Embeddings: config.EmbeddingsConfig{API: "vertex", BaseURL: "https://example.com/publishers/google/models", Model: "gemini-embedding-001"}},
			wantAPISource: "KATA_SEARCH_EMBEDDINGS_API",
		},
		{
			name:    "vertex TOML whitespace",
			content: "[search.embeddings]\napi = ' vertex '\nbase_url = 'https://example.com/publishers/google/models'\nmodel = 'gemini-embedding-001'\n",
			want:    config.SearchConfig{Embeddings: config.EmbeddingsConfig{API: "vertex", BaseURL: "https://example.com/publishers/google/models", Model: "gemini-embedding-001"}},
		},
		{
			name:    "unrelated invalid web config",
			content: "[search.embeddings]\nbase_url = \"https://embedding.example/v1\"\nmodel = \"example-model\"\ndims = 2\n[web]\npublic_origin = \"http://daemon.example\"\n",
			want:    config.SearchConfig{Embeddings: config.EmbeddingsConfig{BaseURL: "https://embedding.example/v1", Model: "example-model", Dims: 2}},
		},
		{
			name: "environment without file",
			env: map[string]string{
				"KATA_SEARCH_EMBEDDINGS_BASE_URL": "https://embedding.example/v1",
				"KATA_SEARCH_EMBEDDINGS_MODEL":    "example-model",
				"KATA_SEARCH_EMBEDDINGS_DIMS":     "2",
			},
			want: config.SearchConfig{Embeddings: config.EmbeddingsConfig{BaseURL: "https://embedding.example/v1", Model: "example-model", Dims: 2}},
		},
		{
			name:      "partial environment without file",
			env:       map[string]string{"KATA_SEARCH_EMBEDDINGS_BASE_URL": "https://embedding.example/v1"},
			wantError: "base_url and model must both be set or both omitted",
		},
		{
			name:      "invalid dimensions without file",
			env:       map[string]string{"KATA_SEARCH_EMBEDDINGS_DIMS": "-1"},
			wantError: "KATA_SEARCH_EMBEDDINGS_DIMS must be a non-negative integer",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			clearEmbeddingEnv(t)
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			if tc.content != "" {
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.content), 0o600))
			}
			got, err := config.ReadSearchConfig()
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			if tc.wantAPISource != "" {
				cfg, err := config.ReadDaemonConfig()
				require.NoError(t, err)
				require.Equal(t, tc.wantAPISource, cfg.Sources["search_embeddings_api"])
			}
		})
	}
}

func TestReadDaemonConfigTreatsClientSectionsAsOpaque(t *testing.T) {
	for _, tc := range []struct {
		name, section string
	}{
		{name: "display", section: `
[display]
markdown_renderer = "not-an-array"
future_option = true
`},
		{name: "create", section: `
[create]
default_priority = "invalid client preference"
unknown_key = true
[create.future]
option = 5
`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.section), 0o600))

			_, err := config.ReadDaemonConfig()
			require.NoError(t, err)
		})
	}
}

func TestReadAuthConfigTreatsClientSectionsAsOpaque(t *testing.T) {
	tests := []struct {
		name    string
		section string
	}{
		{
			name: "valid renderer argv",
			section: `
[display]
markdown_renderer = ["renderer", "--style", "dark theme", "-"]
`,
		},
		{
			name: "malformed renderer and unknown display key",
			section: `
[display]
markdown_renderer = "not-an-array"
future_option = true
`,
		},
		{
			name: "malformed priority and unknown create keys",
			section: `
[create]
default_priority = "invalid client preference"
unknown_key = true
[create.future]
option = 5
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[auth]
token = "client-token"
trust_private_network = true
`+tt.section), 0o600))

			got, err := config.ReadAuthConfig()
			require.NoError(t, err)
			assert.Equal(t, "client-token", got.Token)
			assert.True(t, got.TrustPrivateNetwork)
		})
	}
}

func TestReadAuthConfigRejectsUnknownNonDisplayKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[auth]
token = "client-token"

[display_typo]
markdown_renderer = ["renderer"]
`), 0o600))

	_, err := config.ReadAuthConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "display_typo.markdown_renderer")
}

func TestReadDaemonConfig_Missing(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Empty(t, cfg.Listen)
}

func TestReadDaemonConfig_ReadsListen(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte(`listen = "100.64.0.5:7777"`+"\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Equal(t, "100.64.0.5:7777", cfg.Listen)
}

func TestReadDaemonConfigReadsAutostartIdleTimeout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("autostart_idle_timeout = \"15m\"\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	timeout, err := cfg.AutostartIdleTimeoutDuration()
	require.NoError(t, err)
	assert.Equal(t, 15*time.Minute, timeout)
}

func TestReadDaemonConfigAutostartIdleTimeoutEnvironmentOverridesFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_AUTOSTART_IDLE_TIMEOUT", "45s")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("autostart_idle_timeout = \"15m\"\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	timeout, err := cfg.AutostartIdleTimeoutDuration()
	require.NoError(t, err)
	assert.Equal(t, 45*time.Second, timeout)
}

func TestReadDaemonConfigRejectsTooShortAutostartIdleTimeout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("autostart_idle_timeout = \"9s\"\n"), 0o600))

	_, err := config.ReadDaemonConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "at least 10s")
}

func TestReadDaemonConfigReadsTimezone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("timezone = \"  America/Los_Angeles  \"\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Equal(t, "America/Los_Angeles", cfg.Timezone)
}

func TestReadDaemonConfigRejectsInvalidTimezone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("timezone = \"Not/AZone\"\n"), 0o600))

	_, err := config.ReadDaemonConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "timezone")
}

func TestReadDaemonConfig_TrimsWhitespace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte(`listen = "  127.0.0.1:7777  "`+"\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:7777", cfg.Listen)
}

func TestReadDaemonConfigWeb(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[web]
listen = " 127.0.0.1:27123 "
public_origin = " HTTPS://Daemon.Example:8443/ "
allowed_hosts = [" Spoke-A:7374 ", "DAEMON.EXAMPLE"]
`), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:27123", cfg.Web.Listen)
	assert.Equal(t, "https://daemon.example:8443", cfg.Web.PublicOrigin)
	assert.Equal(t, []string{"spoke-a:7374", "daemon.example"}, cfg.Web.AllowedHosts)
}

func TestReadDaemonConfigWebCanonicalizesDefaultOriginPorts(t *testing.T) {
	for _, tt := range []struct {
		origin string
		want   string
	}{
		{origin: "http://daemon.example:80", want: "http://daemon.example"},
		{origin: "https://daemon.example:443", want: "https://daemon.example"},
	} {
		t.Run(tt.origin, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
				"[auth]\ntrust_private_network = true\n\n[web]\npublic_origin = \""+tt.origin+"\"\n",
			), 0o600))

			cfg, err := config.ReadDaemonConfig()
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.Web.PublicOrigin)
		})
	}
}

func TestReadDaemonConfigWebRejectsInvalidAllowedHost(t *testing.T) {
	for _, host := range []string{
		"https://daemon.example", "daemon.example/path", "user-a@daemon.example",
		":7374", "daemon.example:", "daemon.example:99999", "::1",
	} {
		t.Run(host, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
				"[web]\nallowed_hosts = [\""+host+"\"]\n",
			), 0o600))

			_, err := config.ReadDaemonConfig()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "web.allowed_hosts")
		})
	}
}

func TestReadDaemonConfigWebAllowedHostsEnvironment(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_WEB_ALLOWED_HOSTS", " spoke-a:7374, DAEMON.EXAMPLE ")

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Equal(t, []string{"spoke-a:7374", "daemon.example"}, cfg.Web.AllowedHosts)
}

func TestReadDaemonConfigWebLocalHostnames(t *testing.T) {
	const local = "[web]\npublic_origin = \"http://kata.example\"\nlocal_hostnames = [\" Kata.Example \"]\n"
	for _, tt := range []struct {
		name    string
		content string
		env     map[string]string
		wantErr string
	}{
		{name: "plain HTTP needs no network trust", content: local},
		{name: "keeps network trust for other targets", content: local + "[auth]\ntrust_private_network = true\n"},
		{name: "no public origin", content: "[web]\nlocal_hostnames = [\"kata.example\"]\n", wantErr: "web.public_origin"},
		{
			name:    "hostname does not match origin",
			content: "[web]\npublic_origin = \"https://daemon.example\"\nlocal_hostnames = [\"kata.example\"]\n",
			wantErr: "web.public_origin",
		},
		{
			name: "environment origin does not match", content: local,
			env: map[string]string{"KATA_WEB_PUBLIC_ORIGIN": "https://daemon.example"}, wantErr: "web.public_origin",
		},
		{name: "allowed hosts", content: local + "allowed_hosts = [\"backend.example\"]\n", wantErr: "web.allowed_hosts"},
		{
			name: "environment allowed hosts", content: local,
			env: map[string]string{"KATA_WEB_ALLOWED_HOSTS": "backend.example"}, wantErr: "web.allowed_hosts",
		},
		{
			name:    "trusted proxy",
			content: local + "[auth.proxy]\ntrusted_actor_header = \"X-Actor\"\ntrusted_proxy_listeners = [\"127.0.0.1:7777\"]\n",
			wantErr: "auth.proxy",
		},
		{
			name:    "unauthenticated network writes",
			content: local + "[auth]\nallow_unauthenticated_private_network_writes = true\n",
			wantErr: "auth.allow_unauthenticated_private_network_writes",
		},
		{
			name:    "token identity keeps the plain HTTP rule",
			content: local + "[auth]\nrequire_token_identity = true\n",
			wantErr: "auth.trust_private_network",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			for name, value := range tt.env {
				t.Setenv(name, value)
			}
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tt.content), 0o600))

			cfg, err := config.ReadDaemonConfig()
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, []string{"kata.example"}, cfg.Web.LocalHostnames)
		})
	}
}

func TestReadDaemonConfigWebRejectsInvalidLocalHostname(t *testing.T) {
	for _, host := range []string{
		"", "http://kata.example", "kata.example:8080", "*.example", ".example", "192.0.2.10", "[2001:db8::1]",
	} {
		t.Run(host, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
				"[web]\npublic_origin = \"https://daemon.example\"\nlocal_hostnames = [\"daemon.example\", \""+host+"\"]\n",
			), 0o600))

			_, err := config.ReadDaemonConfig()
			require.ErrorContains(t, err, "web.local_hostnames")
		})
	}
}

func TestReadDaemonConfigWebRejectsInvalidPublicOrigin(t *testing.T) {
	tests := []struct {
		name   string
		origin string
	}{
		{name: "relative", origin: "daemon.example"},
		{name: "unsupported scheme", origin: "ftp://daemon.example"},
		{name: "credentials", origin: "https://user-a@daemon.example"},
		{name: "path", origin: "https://daemon.example/kata"},
		{name: "query", origin: "https://daemon.example?mode=web"},
		{name: "fragment", origin: "https://daemon.example#session"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
				"[web]\npublic_origin = \""+tt.origin+"\"\n",
			), 0o600))

			_, err := config.ReadDaemonConfig()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "web.public_origin")
		})
	}
}

func TestReadDaemonConfigWebRejectsUntrustedHTTPPublicOrigin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[web]
public_origin = "http://daemon.example"
`), 0o600))

	_, err := config.ReadDaemonConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "trust_private_network")
}

func TestReadDaemonConfigWebAllowsTrustedHTTPPublicOrigin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[auth]
trust_private_network = true

[web]
public_origin = "http://daemon.example"
`), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Equal(t, "http://daemon.example", cfg.Web.PublicOrigin)
}

func TestReadDaemonConfigWebAllowsLoopbackHTTPPublicOrigin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[web]
public_origin = "http://127.0.0.1:27123"
`), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:27123", cfg.Web.PublicOrigin)
}

func TestReadDaemonConfig_ReadsTUIMouse(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[tui]\nmouse = true\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.True(t, cfg.TUI.Mouse)
}

func TestReadDaemonConfig_ReadsDaemonCatalog(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
active_daemon = "remote"

[[daemon]]
name = "local"
local = true

[[daemon]]
name = "remote"
url = "https://kata.example.test"
token = "target-token"
allow_insecure = true
`), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Len(t, cfg.Daemons, 2)
	assert.Equal(t, "remote", cfg.ActiveDaemon)
	assert.Equal(t, config.CatalogDaemonConfig{Name: "local", Local: true}, cfg.Daemons[0])
	assert.Equal(t, config.CatalogDaemonConfig{
		Name:          "remote",
		URL:           "https://kata.example.test",
		Token:         "target-token",
		AllowInsecure: true,
	}, cfg.Daemons[1])
}

func TestReadDaemonConfig_RejectsDuplicateDaemonNames(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[[daemon]]
name = "prod"
local = true

[[daemon]]
name = "prod"
url = "https://kata.example.test"
`), 0o600))

	_, err := config.ReadDaemonConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "duplicate daemon name")
	assert.Contains(t, err.Error(), "prod")
}

func TestReadDaemonConfig_RejectsDaemonWithLocalAndURL(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[[daemon]]
name = "ambiguous"
local = true
url = "https://kata.example.test"
`), 0o600))

	_, err := config.ReadDaemonConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "local")
	assert.Contains(t, err.Error(), "url")
}

func TestReadDaemonConfig_RejectsActiveDaemonMissingFromCatalog(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
active_daemon = "missing"

[[daemon]]
name = "local"
local = true
`), 0o600))

	_, err := config.ReadDaemonConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "active_daemon")
	assert.Contains(t, err.Error(), "missing")
}

func TestReadDaemonConfig_TrimsDaemonFields(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
active_daemon = "  remote  "

[[daemon]]
name = "  remote  "
url = "  https://kata.example.test  "
token = "  target-token  "
`), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Len(t, cfg.Daemons, 1)
	assert.Equal(t, "remote", cfg.ActiveDaemon)
	assert.Equal(t, "remote", cfg.Daemons[0].Name)
	assert.Equal(t, "https://kata.example.test", cfg.Daemons[0].URL)
	assert.Equal(t, "target-token", cfg.Daemons[0].Token)
}

func TestReadDaemonConfig_PreservesDaemonTokenEnv(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_WORK_TOKEN", "secret-from-env")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[[daemon]]
name = "work"
url = "https://kata.example.test"
token_env = "KATA_WORK_TOKEN"
`), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Len(t, cfg.Daemons, 1)
	assert.Empty(t, cfg.Daemons[0].Token)
	assert.Equal(t, "KATA_WORK_TOKEN", cfg.Daemons[0].TokenEnv,
		"token_env resolution is deferred until a daemon target is selected")
}

func TestReadDaemonConfig_AllowsInactiveDaemonTokenEnvUnset(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_WORK_TOKEN", "")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
active_daemon = "local"

[[daemon]]
name = "local"
local = true

[[daemon]]
name = "work"
url = "https://kata.example.test"
token_env = "KATA_WORK_TOKEN"
`), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Len(t, cfg.Daemons, 2)
	assert.Equal(t, "KATA_WORK_TOKEN", cfg.Daemons[1].TokenEnv)
	assert.Empty(t, cfg.Daemons[1].Token)
}

func TestReadDaemonConfig_TrimsDaemonTokenEnv(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_WORK_TOKEN", "secret-from-env")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[[daemon]]
name = "work"
url = "https://kata.example.test"
token_env = "  KATA_WORK_TOKEN  "
`), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Len(t, cfg.Daemons, 1)
	assert.Equal(t, "KATA_WORK_TOKEN", cfg.Daemons[0].TokenEnv)
	assert.Empty(t, cfg.Daemons[0].Token)
}

func TestReadDaemonConfigFederationProjects(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_TEAM_HUB_TOKEN", "")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[[daemon]]
name = "team-hub"
url = "https://hub.example"
token_env = "KATA_TEAM_HUB_TOKEN"

[[federation.project]]
hub = " team-hub "
spoke_project = " spoke-project "
hub_project = " hub-project "
actor = " user-a "
`), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Len(t, cfg.Federation.Projects, 1)
	assert.Equal(t, config.FederationProjectConfig{
		Hub:          "team-hub",
		SpokeProject: "spoke-project",
		HubProject:   "hub-project",
		Actor:        "user-a",
	}, cfg.Federation.Projects[0])

	target, ok := cfg.CatalogDaemon("team-hub")
	require.True(t, ok)
	assert.Equal(t, config.CatalogDaemonConfig{ //nolint:gosec // TokenEnv is an environment variable name, not a credential.
		Name:     "team-hub",
		URL:      "https://hub.example",
		TokenEnv: "KATA_TEAM_HUB_TOKEN",
	}, target, "the catalog entry remains the source of URL and auth policy")
}

func TestReadDaemonConfigRejectsInvalidFederationProjects(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		wantErr string
	}{
		{
			name: "empty hub",
			config: `
[[federation.project]]
hub = " "
spoke_project = "spoke-project"
hub_project = "hub-project"
actor = "user-a"
`,
			wantErr: "federation.project[0].hub",
		},
		{
			name: "empty spoke project",
			config: `
[[federation.project]]
hub = "team-hub"
spoke_project = " "
hub_project = "hub-project"
actor = "user-a"
`,
			wantErr: "federation.project[0].spoke_project",
		},
		{
			name: "empty hub project",
			config: `
[[federation.project]]
hub = "team-hub"
spoke_project = "spoke-project"
hub_project = " "
actor = "user-a"
`,
			wantErr: "federation.project[0].hub_project",
		},
		{
			name: "empty actor",
			config: `
[[federation.project]]
hub = "team-hub"
spoke_project = "spoke-project"
hub_project = "hub-project"
actor = " "
`,
			wantErr: "federation.project[0].actor",
		},
		{
			name: "invalid spoke project name",
			config: `
[[daemon]]
name = "team-hub"
url = "https://hub.example"

[[federation.project]]
hub = "team-hub"
spoke_project = "spoke\u0007project"
hub_project = "hub-project"
actor = "user-a"
`,
			wantErr: "federation.project[0].spoke_project",
		},
		{
			name: "invalid hub project name",
			config: `
[[daemon]]
name = "team-hub"
url = "https://hub.example"

[[federation.project]]
hub = "team-hub"
spoke_project = "spoke-project"
hub_project = "hub\u0007project"
actor = "user-a"
`,
			wantErr: "federation.project[0].hub_project",
		},
		{
			name: "unknown catalog name",
			config: `
[[federation.project]]
hub = "missing-hub"
spoke_project = "spoke-project"
hub_project = "hub-project"
actor = "user-a"
`,
			wantErr: `hub "missing-hub" is not in daemon catalog`,
		},
		{
			name: "local catalog target",
			config: `
[[daemon]]
name = "local-hub"
local = true

[[federation.project]]
hub = "local-hub"
spoke_project = "spoke-project"
hub_project = "hub-project"
actor = "user-a"
`,
			wantErr: `hub "local-hub" must reference a remote daemon with url`,
		},
		{
			name: "URL-less catalog target",
			config: `
[[daemon]]
name = "team-hub"

[[federation.project]]
hub = "team-hub"
spoke_project = "spoke-project"
hub_project = "hub-project"
actor = "user-a"
`,
			wantErr: "exactly one of local or url is required",
		},
		{
			name: "duplicate spoke project",
			config: `
[[daemon]]
name = "team-hub"
url = "https://hub.example"

[[federation.project]]
hub = "team-hub"
spoke_project = "spoke-project"
hub_project = "hub-project-a"
actor = "user-a"

[[federation.project]]
hub = "team-hub"
spoke_project = "spoke-project"
hub_project = "hub-project-b"
actor = "user-b"
`,
			wantErr: `duplicate spoke_project "spoke-project"`,
		},
		{
			name: "exact duplicate hub target",
			config: `
[[daemon]]
name = "team-hub"
url = "https://hub.example"

[[federation.project]]
hub = "team-hub"
spoke_project = "spoke-project-a"
hub_project = "hub-project"
actor = "user-a"

[[federation.project]]
hub = "team-hub"
spoke_project = "spoke-project-b"
hub_project = "hub-project"
actor = "user-b"
`,
			wantErr: `duplicate hub target "https://hub.example"/"hub-project"`,
		},
		{
			name: "canonical hub aliases target the same project",
			config: `
[[daemon]]
name = "team-hub-a"
url = "https://Hub.Example:443"

[[daemon]]
name = "team-hub-b"
url = "https://hub.example"

[[federation.project]]
hub = "team-hub-a"
spoke_project = "spoke-project-a"
hub_project = "hub-project"
actor = "user-a"

[[federation.project]]
hub = "team-hub-b"
spoke_project = "spoke-project-b"
hub_project = "hub-project"
actor = "user-b"
`,
			wantErr: `duplicate hub target "https://hub.example"/"hub-project"`,
		},
		{
			name: "unknown mapping key",
			config: `
[[federation.project]]
hub = "team-hub"
spoke_project = "spoke-project"
hub_project = "hub-project"
actor = "user-a"
credential = "not-allowed"
`,
			wantErr: "federation.project.credential",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tt.config), 0o600))

			_, err := config.ReadDaemonConfig()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestReadDaemonConfig_GitHubSyncDefaultsTokenEnv(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)

	assert.Equal(t, "KATA_GITHUB_TOKEN", cfg.GitHubSync.TokenEnvName())
	assert.Equal(t, "github.com", cfg.GitHubSync.TokenHostName())
	assert.Empty(t, cfg.GitHubSync.Apps)
}

func TestReadDaemonConfig_ReadsGitHubSyncConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_GITHUB_TOKEN", "secret-from-env")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[github_sync]
token_env = "EXAMPLE_GITHUB_TOKEN"
token_host = " GitHub.Example "

[[github_sync.app]]
host = " GitHub.Example "
owner = " Example-Owner "
app_id = 12345
installation_id = 67890
private_key_path = " /secure/example-app.pem "
`), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)

	assert.Equal(t, "EXAMPLE_GITHUB_TOKEN", cfg.GitHubSync.TokenEnvName())
	assert.Equal(t, "github.example", cfg.GitHubSync.TokenHostName())
	require.Len(t, cfg.GitHubSync.Apps, 1)
	app := cfg.GitHubSync.Apps[0]
	assert.Equal(t, "github.example", app.Host)
	assert.Equal(t, "Example-Owner", app.Owner)
	assert.Equal(t, int64(12345), app.AppID)
	assert.Equal(t, int64(67890), app.InstallationID)
	assert.Equal(t, "/secure/example-app.pem", app.PrivateKeyPath)
}

func TestReadDaemonConfig_GitHubSyncRejectsDuplicateApps(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[[github_sync.app]]
host = "github.example"
owner = "Example-Owner"
app_id = 1
installation_id = 2
private_key_path = "/secure/one.pem"

[[github_sync.app]]
host = "GITHUB.EXAMPLE"
owner = "example-owner"
app_id = 3
installation_id = 4
private_key_path = "/secure/two.pem"
`), 0o600))

	_, err := config.ReadDaemonConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "github_sync.app")
	assert.Contains(t, err.Error(), "duplicate")
	assert.Contains(t, err.Error(), "github.example")
	assert.Contains(t, err.Error(), "example-owner")
}

func TestReadDaemonConfig_GitHubSyncRejectsIncompleteApp(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[[github_sync.app]]
owner = "example-owner"
app_id = 1
installation_id = 2
`), 0o600))

	_, err := config.ReadDaemonConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "github_sync.app")
	assert.Contains(t, err.Error(), "private_key_path")
}

func TestReadDaemonConfig_GitHubSyncRejectsNegativeAppIDs(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		wantErr string
	}{
		{
			name: "app id",
			config: `
[[github_sync.app]]
owner = "example-owner"
app_id = -1
installation_id = 2
private_key_path = "/secure/example.pem"
`,
			wantErr: "app_id",
		},
		{
			name: "installation id",
			config: `
[[github_sync.app]]
owner = "example-owner"
app_id = 1
installation_id = -2
private_key_path = "/secure/example.pem"
`,
			wantErr: "installation_id",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tt.config), 0o600))

			_, err := config.ReadDaemonConfig()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "github_sync.app")
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestReadDaemonConfig_ThrottleDefaultsDisabled(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.False(t, cfg.Close.Throttle.ThrottleEnabled(),
		"absent [close.throttle] must default sibling-burst throttling off")
}

func TestReadDaemonConfig_ThrottleExplicitlyDisabled(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[close.throttle]\nenabled = false\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.False(t, cfg.Close.Throttle.ThrottleEnabled())
}

func TestReadDaemonConfig_ThrottleExplicitlyEnabled(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[close.throttle]\nenabled = true\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.True(t, cfg.Close.Throttle.ThrottleEnabled())
}

func TestReadDaemonConfig_ThrottleWindow(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[close.throttle]\nenabled = true\nwindow = \"2m\"\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	window, err := cfg.Close.Throttle.ThrottleWindow()
	require.NoError(t, err)
	assert.Equal(t, 2*time.Minute, window)
}

func TestReadDaemonConfig_ThrottleWindowRejectsInvalidDuration(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[close.throttle]\nwindow = \"eventually\"\n"), 0o600))

	_, err := config.ReadDaemonConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "close.throttle.window")
}

func TestReadDaemonConfig_RejectsMalformed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte(`listen = `+"\n"), 0o600)) // unterminated

	_, err := config.ReadDaemonConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "config.toml")
}

func TestReadDaemonConfig_ReadsAuthToken(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_AUTH_TOKEN", "")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[auth]\ntoken = \"abc-123\"\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Equal(t, "abc-123", cfg.Auth.Token)
}

func TestReadDaemonConfig_ReadsAuthTrustPrivateNetwork(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[auth]\ntrust_private_network = true\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.True(t, cfg.Auth.TrustPrivateNetwork)
}

func TestReadDaemonConfig_ReadsAllowUnauthenticatedPrivateNetworkWrites(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_ALLOW_UNAUTHENTICATED_PRIVATE_NETWORK_WRITES", "")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[auth]\nallow_unauthenticated_private_network_writes = true\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.True(t, cfg.Auth.AllowUnauthenticatedPrivateNetworkWrites)
}

func TestReadDaemonConfig_ReadsRequireTokenIdentity(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[auth]\nrequire_token_identity = true\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.True(t, cfg.Auth.RequireTokenIdentity)
}

func TestReadDaemonConfig_ReadsAllowIdentityConnectorAdministration(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[auth]\nallow_identity_connector_administration = true\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.True(t, cfg.Auth.AllowIdentityConnectorAdministration)
}

func TestReadDaemonConfig_AllowIdentityConnectorAdministrationDefaultsDisabled(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_ALLOW_IDENTITY_CONNECTOR_ADMINISTRATION", "")

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.False(t, cfg.Auth.AllowIdentityConnectorAdministration)
}

func TestReadDaemonConfig_AllowIdentityConnectorAdministrationEnvOverridesTOML(t *testing.T) {
	for _, value := range []string{"1", "true"} {
		t.Run(value, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			t.Setenv("KATA_ALLOW_IDENTITY_CONNECTOR_ADMINISTRATION", value)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
				[]byte("[auth]\nallow_identity_connector_administration = false\n"), 0o600))

			cfg, err := config.ReadDaemonConfig()
			require.NoError(t, err)
			assert.True(t, cfg.Auth.AllowIdentityConnectorAdministration)
		})
	}
}

func TestReadDaemonConfig_AuthTrustPrivateNetworkEnvOverridesTOML(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "1")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[auth]\ntrust_private_network = false\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.True(t, cfg.Auth.TrustPrivateNetwork)
}

func TestReadDaemonConfig_AllowUnauthenticatedPrivateNetworkWritesEnvOverridesTOML(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_ALLOW_UNAUTHENTICATED_PRIVATE_NETWORK_WRITES", "1")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[auth]\nallow_unauthenticated_private_network_writes = false\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.True(t, cfg.Auth.AllowUnauthenticatedPrivateNetworkWrites)
}

func TestReadDaemonConfig_AuthTokenEnvOverridesTOML(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_AUTH_TOKEN", "from-env")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[auth]\ntoken = \"from-toml\"\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Equal(t, "from-env", cfg.Auth.Token,
		"KATA_AUTH_TOKEN must override config.toml")
}

func TestReadDaemonConfig_AutostartIdentityModeKeepsConfiguredBootstrapToken(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_AUTH_TOKEN", "client-db-token")
	t.Setenv("KATA_AUTOSTART", "1")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[auth]\ntoken = \"bootstrap-token\"\nrequire_token_identity = true\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Equal(t, "bootstrap-token", cfg.Auth.Token)
}

func TestReadDaemonConfig_AutostartIdentityModeKeepsConfiguredTokenFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_AUTOSTART", "1")
	configuredTokenFile := filepath.Join(home, "bootstrap-token")
	envTokenFile := filepath.Join(home, "client-token")
	t.Setenv("KATA_AUTH_TOKEN_FILE", envTokenFile)
	writePrivateCredentialFixture(t, configuredTokenFile, []byte("bootstrap-token\n"))
	writePrivateCredentialFixture(t, envTokenFile, []byte("client-db-token\n"))
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte(fmt.Sprintf("[auth]\ntoken_file = %q\nrequire_token_identity = true\n", configuredTokenFile)), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Equal(t, configuredTokenFile, cfg.Auth.TokenFile)
	assert.Equal(t, "bootstrap-token", cfg.Auth.Token)
}

func TestReadDaemonConfig_AuthTokenEnvWorksWithoutTOML(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_AUTH_TOKEN", "from-env")

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Equal(t, "from-env", cfg.Auth.Token)
}

func TestReadDaemonConfig_AuthTokenAbsent(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_AUTH_TOKEN", "")
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Empty(t, cfg.Auth.Token)
}

func TestReadDaemonConfig_AuthProxy(t *testing.T) {
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
	t.Setenv("KATA_TRUSTED_ACTOR_HEADER", "")
	t.Setenv("KATA_TRUSTED_PROXY_LISTENERS", "")

	dir := t.TempDir()
	t.Setenv("KATA_HOME", dir)
	path := filepath.Join(dir, "config.toml")
	body := `
[auth]
token = "tok"

[auth.proxy]
trusted_actor_header = "X-Kata-Actor"
trusted_proxy_listeners = ["unix:///run/kata/proxy.sock", "100.64.0.5:7777"]
`
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Equal(t, "X-Kata-Actor", cfg.Auth.Proxy.TrustedActorHeader)
	require.Equal(t,
		[]string{"unix:///run/kata/proxy.sock", "100.64.0.5:7777"},
		cfg.Auth.Proxy.TrustedProxyListeners)
}

func TestApplyDaemonConfigEnv_AuthProxyHeader(t *testing.T) {
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
	t.Setenv("KATA_TRUSTED_ACTOR_HEADER", "X-Env-Actor")
	t.Setenv("KATA_TRUSTED_PROXY_LISTENERS", "")

	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	// Listeners are set in TOML so the resolved config is complete; this
	// test asserts only that the env header beats the TOML header.
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[auth.proxy]\ntrusted_actor_header = \"X-Toml-Actor\"\ntrusted_proxy_listeners = [\"unix:///s\"]\n"), 0o600))
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Equal(t, "X-Env-Actor", cfg.Auth.Proxy.TrustedActorHeader,
		"KATA_TRUSTED_ACTOR_HEADER must override config.toml")
}

func TestReadDaemonConfig_RejectsHeaderWithoutListeners(t *testing.T) {
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
	t.Setenv("KATA_TRUSTED_ACTOR_HEADER", "")
	t.Setenv("KATA_TRUSTED_PROXY_LISTENERS", "")

	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[auth.proxy]\ntrusted_actor_header = \"X-Kata-Actor\"\n"), 0o600))

	_, err := config.ReadDaemonConfig()
	require.Error(t, err,
		"header set without listeners must reject at config load, not silently no-op")
	assert.Contains(t, err.Error(), "trusted_proxy_listeners",
		"error must name the missing key so the operator can fix it")
}

func TestReadDaemonConfig_RejectsEnvOnlyHeaderWithoutListeners(t *testing.T) {
	// No config.toml. Env supplies a header but no listeners. The
	// missing-file path used to short-circuit before validation, so this
	// would silently start with proxy attribution effectively off — the
	// exact misconfig the file-present path rejects. Both paths must
	// agree.
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
	t.Setenv("KATA_TRUSTED_ACTOR_HEADER", "X-Kata-Actor")
	t.Setenv("KATA_TRUSTED_PROXY_LISTENERS", "")
	t.Setenv("KATA_HOME", t.TempDir())

	_, err := config.ReadDaemonConfig()
	require.Error(t, err,
		"env-only header without listeners must reject same as TOML-only")
	assert.Contains(t, err.Error(), "trusted_proxy_listeners")
}

func TestReadDaemonConfig_AcceptsListenersWithoutHeader(t *testing.T) {
	// listeners without a header is dead config: the mode is off (no
	// principal overwrite ever happens), so it has no security impact.
	// Accept it silently so partial configs in the safe direction don't
	// block daemon start.
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
	t.Setenv("KATA_TRUSTED_ACTOR_HEADER", "")
	t.Setenv("KATA_TRUSTED_PROXY_LISTENERS", "")

	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[auth.proxy]\ntrusted_proxy_listeners = [\"unix:///s\"]\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Empty(t, cfg.Auth.Proxy.TrustedActorHeader)
	assert.Equal(t, []string{"unix:///s"}, cfg.Auth.Proxy.TrustedProxyListeners)
}

func TestReadDaemonConfig_EnvCompletesPartialTOMLProxy(t *testing.T) {
	// TOML supplies only the header (would be rejected alone); env adds
	// listeners. Validation runs after env merge, so this is valid.
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
	t.Setenv("KATA_TRUSTED_ACTOR_HEADER", "")
	t.Setenv("KATA_TRUSTED_PROXY_LISTENERS", "unix:///s")

	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[auth.proxy]\ntrusted_actor_header = \"X-Kata-Actor\"\n"), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Equal(t, "X-Kata-Actor", cfg.Auth.Proxy.TrustedActorHeader)
	assert.Equal(t, []string{"unix:///s"}, cfg.Auth.Proxy.TrustedProxyListeners)
}

func TestReadDaemonConfig_StorageDSN(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{name: "reads dsn", raw: "postgres://db/kata", want: "postgres://db/kata"},
		{name: "trims dsn", raw: "  postgres://db/kata  ", want: "postgres://db/kata"},
		{name: "empty is zero", raw: "", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
				[]byte("[storage]\ndsn = \""+tc.raw+"\"\n"), 0o600))

			cfg, err := config.ReadDaemonConfig()
			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.Storage.DSN)
		})
	}
}

func TestReadDaemonConfig_ReadsPostgresRuntimePolicy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[storage]
dsn = "postgres://db/kata"

[storage.postgres]
schema = "service_store"
mode = "validate"
schema_owner = "service_schema_owner"
allow_insecure = true
`), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Equal(t, "service_store", cfg.Storage.Postgres.Schema)
	assert.Equal(t, "validate", cfg.Storage.Postgres.Mode)
	assert.Equal(t, "service_schema_owner", cfg.Storage.Postgres.SchemaOwner)
	assert.True(t, cfg.Storage.Postgres.AllowInsecure)
}

func TestReadDaemonConfig_PostgresEnvironmentOverridesTOML(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_POSTGRES_SCHEMA", "environment_store")
	t.Setenv("KATA_POSTGRES_SCHEMA_MODE", "validate")
	t.Setenv("KATA_POSTGRES_SCHEMA_OWNER", " Environment Owner ")
	t.Setenv("KATA_POSTGRES_ALLOW_INSECURE", "1")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[storage.postgres]
schema = "file_store"
mode = "bootstrap"
`), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Equal(t, "environment_store", cfg.Storage.Postgres.Schema)
	assert.Equal(t, "validate", cfg.Storage.Postgres.Mode)
	assert.Equal(t, " Environment Owner ", cfg.Storage.Postgres.SchemaOwner)
	assert.True(t, cfg.Storage.Postgres.AllowInsecure)
}

func TestReadDaemonConfig_StorageRejectsUnknownKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[storage]\nfoo = \"bar\"\n"), 0o600))

	_, err := config.ReadDaemonConfig()
	require.Error(t, err, "meta.Undecoded() must catch typo'd storage keys")
	assert.Contains(t, err.Error(), "storage.foo")
}

func TestReadDaemonConfig_SearchEmbeddingsOffRejectsInvalidEnvironment(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_SEARCH_EMBEDDINGS_DIMS", "invalid")
	t.Setenv("KATA_SEARCH_EMBEDDINGS_BASE_URL", "https://embedding.example/v1")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[search.embeddings]\noff = true\nlocal = true\n"), 0o600))
	_, err := config.ReadDaemonConfig()
	require.ErrorContains(t, err, "KATA_SEARCH_EMBEDDINGS_DIMS")
}

func TestReadDaemonConfig_SearchEmbeddingsOffPreservesProvider(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[search.embeddings]\noff = true\nlocal = true\n"), 0o600))
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.True(t, cfg.Search.Embeddings.HasProvider())
	require.True(t, cfg.Search.Embeddings.Local)
	require.False(t, cfg.Search.Embeddings.Enabled())
	require.False(t, cfg.Search.Embeddings.UsesLocal())
}

func TestReadDaemonConfig_SearchEmbeddingsValid(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[search.embeddings]
base_url = "http://localhost:11434/v1"
model = "nomic-embed-text"
model_context_tokens = 32000
max_batch_tokens = 120000
`), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.True(t, cfg.Search.Embeddings.Enabled(),
		"base_url + model present must enable embeddings")
	assert.Equal(t, "http://localhost:11434/v1", cfg.Search.Embeddings.BaseURL)
	assert.Equal(t, "nomic-embed-text", cfg.Search.Embeddings.Model)
	assert.Equal(t, 32000, cfg.Search.Embeddings.ModelContextTokens)
	assert.Equal(t, 120000, cfg.Search.Embeddings.MaxBatchTokens)
}

func TestReadDaemonConfig_SearchEmbeddingsDisabledWhenAbsent(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.False(t, cfg.Search.Embeddings.Enabled(),
		"absent [search.embeddings] must leave semantic search disabled")
}

func TestReadDaemonConfig_SearchEmbeddingsRejectsBaseURLWithoutModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[search.embeddings]
base_url = "http://localhost:11434/v1"
`), 0o600))

	_, err := config.ReadDaemonConfig()
	require.Error(t, err, "base_url without model is a partial config and must reject")
	assert.Contains(t, err.Error(), "base_url")
	assert.Contains(t, err.Error(), "model")
}

func TestReadDaemonConfig_SearchEmbeddingsRejectsModelWithoutBaseURL(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[search.embeddings]
model = "nomic-embed-text"
`), 0o600))

	_, err := config.ReadDaemonConfig()
	require.Error(t, err, "model without base_url is a partial config and must reject")
	assert.Contains(t, err.Error(), "base_url")
	assert.Contains(t, err.Error(), "model")
}

func TestReadDaemonConfig_SearchEmbeddingsInlineOverridesAPIKeyEnv(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[search.embeddings]
base_url = "http://localhost:11434/v1"
model = "m"
api_key = "x"
api_key_env = "Y"
`), 0o600))

	_, err := config.ReadDaemonConfig()
	require.NoError(t, err, "inline api_key takes precedence over api_key_env")
}

func TestReadDaemonConfig_SearchEmbeddingsRejectsNegativeDims(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[search.embeddings]
base_url = "http://localhost:11434/v1"
model = "m"
dims = -1
`), 0o600))

	_, err := config.ReadDaemonConfig()
	require.Error(t, err, "negative dims must reject")
	assert.Contains(t, err.Error(), "dims")
}

func TestReadDaemonConfig_SearchEmbeddingsCredential(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_EMBED_KEY", "secret-from-env")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[search.embeddings]
base_url = "http://localhost:11434/v1"
model = "m"
api_key_env = "KATA_EMBED_KEY"
`), 0o600))

	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	assert.Empty(t, cfg.Search.Embeddings.APIKey)
	assert.Equal(t, "secret-from-env", cfg.Search.Embeddings.ResolveCredential().Key,
		"api_key_env must resolve from the environment")
}

func TestApplyDaemonConfigEnv_AuthProxyListeners(t *testing.T) {
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
	t.Setenv("KATA_TRUSTED_PROXY_LISTENERS",
		"unix:///s1 , 100.64.0.5:7777 ,, ")

	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[auth.proxy]\ntrusted_proxy_listeners = [\"unix:///toml-only\"]\n"), 0o600))
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Equal(t,
		[]string{"unix:///s1", "100.64.0.5:7777"},
		cfg.Auth.Proxy.TrustedProxyListeners,
		"KATA_TRUSTED_PROXY_LISTENERS must split on commas, trim, drop empties, override config.toml")
}

// Literal affixes must survive config loading, including leading and trailing spaces.
func TestEmbeddingAffixesLoadVerbatim(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[search.embeddings]
base_url = "http://127.0.0.1:9/v1"
model = "example-model"
document_prefix = "title: none | text: "
document_suffix = " document end "
query_prefix = "task: search result | query: "
query_suffix = " query end "
request_dimensions = true
`), 0o600))
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	ec := cfg.Search.Embeddings
	assert.Equal(t, "title: none | text: ", ec.DocumentPrefix)
	assert.Equal(t, " document end ", ec.DocumentSuffix)
	assert.Equal(t, "task: search result | query: ", ec.QueryPrefix)
	assert.Equal(t, " query end ", ec.QuerySuffix)
	assert.True(t, ec.RequestDimensions)
}
