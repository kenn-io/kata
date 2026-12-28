package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDaemonConfigCache_IsolatesCallerMutations(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")

	content := `
active_daemon = "remote-a"

[auth]
auto_token = true
[auth.proxy]
trusted_actor_header = "X-Actor"
trusted_proxy_listeners = ["127.0.0.1:8080"]

[[daemon]]
name = "remote-a"
url = "https://daemon.example"
`
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(content), 0o600))

	cat1, err := ReadDaemonCatalogAndAuthPolicy()
	require.NoError(t, err)
	require.Len(t, cat1.Daemons, 1)
	cat1.Daemons[0].Name = "mutated"

	cat2, err := ReadDaemonCatalogAndAuthPolicy()
	require.NoError(t, err)
	require.Len(t, cat2.Daemons, 1)
	assert.Equal(t, "remote-a", cat2.Daemons[0].Name)

	auth1, err := ReadAuthConfigForPolicy()
	require.NoError(t, err)
	require.NotNil(t, auth1.AutoToken)
	require.Len(t, auth1.Proxy.TrustedProxyListeners, 1)
	*auth1.AutoToken = false
	auth1.Proxy.TrustedProxyListeners[0] = "mutated"

	auth2, err := ReadAuthConfigForPolicy()
	require.NoError(t, err)
	require.NotNil(t, auth2.AutoToken)
	assert.True(t, *auth2.AutoToken)
	assert.Equal(t, []string{"127.0.0.1:8080"}, auth2.Proxy.TrustedProxyListeners)
}

func TestDaemonConfigCache_InvalidatesOnOverwriteAndEnvChange(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_AUTH_TOKEN", "first-token")
	cfgPath := filepath.Join(home, "config.toml")

	require.NoError(t, os.WriteFile(cfgPath, []byte(`
active_daemon = "first"

[[daemon]]
name = "first"
url = "https://first.example"
`), 0o600))

	cat1, err := ReadDaemonCatalogAndAuthPolicy()
	require.NoError(t, err)
	assert.Equal(t, "first", cat1.ActiveDaemon)

	auth1, err := ReadAuthConfig()
	require.NoError(t, err)
	assert.Equal(t, "first-token", auth1.Token)

	// Change env var without modifying file bytes so the cached TOML decode is
	// reused while environment credentials are still re-read.
	t.Setenv("KATA_AUTH_TOKEN", "env-updated-token")
	authEnv, err := ReadAuthConfig()
	require.NoError(t, err)
	assert.Equal(t, "env-updated-token", authEnv.Token)

	// Immediately overwrite file content and change env var again.
	require.NoError(t, os.WriteFile(cfgPath, []byte(`
active_daemon = "second"

[[daemon]]
name = "second"
url = "https://second.example"
`), 0o600))
	t.Setenv("KATA_AUTH_TOKEN", "second-token")

	cat2, err := ReadDaemonCatalogAndAuthPolicy()
	require.NoError(t, err)
	assert.Equal(t, "second", cat2.ActiveDaemon)

	auth2, err := ReadAuthConfig()
	require.NoError(t, err)
	assert.Equal(t, "second-token", auth2.Token)
}

func TestDaemonConfigCache_PreservesNarrowFallbackOnUnrelatedTypeError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DB", "")
	t.Setenv("KATA_DATABASE_URL", "")
	t.Setenv("KATA_AUTH_TOKEN", "")
	cfgPath := filepath.Join(home, "config.toml")

	// timezone is an existing top-level string field on DaemonConfig, so a
	// numeric value forces full DaemonConfig decoding to fail while narrow
	// section-only readers must still succeed.
	content := `
timezone = 12345
active_daemon = "remote-a"
socket_activation = "systemd"
autostart = false

[storage]
dsn = "sqlite:///tmp/example-narrow.db"

[[daemon]]
name = "remote-a"
url = "https://daemon.example"
`
	require.NoError(t, os.WriteFile(cfgPath, []byte(content), 0o600))

	require.Error(t, parseDaemonConfigCached([]byte(content)).err, "full DaemonConfig decode must fail so narrow fallbacks are exercised")

	cat, err := ReadDaemonCatalogAndAuthPolicy()
	require.NoError(t, err)
	assert.Equal(t, "remote-a", cat.ActiveDaemon)

	mode, err := ReadSocketActivationForHome(t.Context(), home)
	require.NoError(t, err)
	assert.Equal(t, "systemd", mode)

	enabled, _, err := ReadAutostartEnabled()
	require.NoError(t, err)
	assert.False(t, enabled)

	storage, _, err := readStorageConfig()
	require.NoError(t, err)
	assert.Equal(t, "sqlite:///tmp/example-narrow.db", storage.DSN)

	_, err = ReadAuthConfigForPolicy()
	require.Error(t, err)
}
