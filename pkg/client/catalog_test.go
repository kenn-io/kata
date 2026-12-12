package client_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/pkg/client"
)

func writeDaemonCatalog(t *testing.T, home, catalog string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(catalog), 0o600))
}

func TestDaemonCatalogIsEmptyWithoutConfig(t *testing.T) {
	isolateKataHome(t)

	daemons, err := client.DaemonCatalog()
	require.NoError(t, err)
	assert.Empty(t, daemons)
}

func TestDaemonCatalogListsEntriesInFileOrderWithoutCredentials(t *testing.T) {
	home := isolateKataHome(t)
	workHome := t.TempDir()
	writeDaemonCatalog(t, home, `active_daemon = "hub"

[[daemon]]
name = "personal"
local = true

[[daemon]]
name = "hub"
url = "https://daemon.example:7443/ignored"
token = "inline-secret"

[[daemon]]
name = "staging"
url = "http://operator:password@100.64.0.5:7777"
token_env = "EXAMPLE_STAGING_TOKEN"
allow_insecure = true

[[daemon]]
name = "file-hub"
url = "https://file.example"
token_file = "/missing/catalog-token"

[[daemon]]
name = "work"
local = true
home = "`+filepath.ToSlash(workHome)+`"
instance_uid = "01HZZZZZZZZZZZZZZZZZZZZZ01"
`)

	daemons, err := client.DaemonCatalog()
	require.NoError(t, err)
	assert.Equal(t, []client.CatalogDaemon{
		{Name: "personal", Local: true, Endpoint: "local", TokenSource: client.TokenSourceNone},
		{Name: "hub", Endpoint: "daemon.example:7443", URL: "https://daemon.example:7443", TokenSource: client.TokenSourceToken, HasToken: true, Active: true},
		{Name: "staging", Endpoint: "100.64.0.5:7777", URL: "http://100.64.0.5:7777", AllowInsecure: true, TokenSource: client.TokenSourceTokenEnv, HasToken: true},
		{Name: "file-hub", Endpoint: "file.example", URL: "https://file.example", TokenSource: client.TokenSourceTokenFile, HasToken: true},
		{Name: "work", Local: true, Endpoint: "local", Home: workHome, InstanceUID: "01HZZZZZZZZZZZZZZZZZZZZZ01", TokenSource: client.TokenSourceNone},
	}, daemons)
}

func TestDaemonCatalogURLNeverCarriesCredentials(t *testing.T) {
	home := isolateKataHome(t)
	socketPath := filepath.Join(t.TempDir(), "kata.sock")
	writeDaemonCatalog(t, home, fmt.Sprintf(`[[daemon]]
name = "creds"
url = "HTTPS://operator:password@Daemon.Example:7443/path?token=query-secret#frag"
allow_insecure = true

[[daemon]]
name = "sock"
url = %q

[[daemon]]
name = "relative"
url = "unix://relative/kata.sock"

[[daemon]]
name = "precedence"
url = "https://daemon.example"
token_file = "/missing/file"
token_env = "EXAMPLE_TOKEN"

[[daemon]]
name = "inline"
url = "https://daemon.example"
token = "inline-secret"
token_file = "/missing/file"

[[daemon]]
name = "default-port"
url = "https://daemon.example:443/base"

[[daemon]]
name = "zone"
url = "http://[fe80::1%%25en0]:7777"
allow_insecure = true

[[daemon]]
name = "blank-token"
url = "https://daemon.example"
token = " "
token_file = "/missing/file"
`, "unix://"+socketPath))

	daemons, err := client.DaemonCatalog()
	require.NoError(t, err)
	require.Len(t, daemons, 8)
	assert.Equal(t, "https://daemon.example:7443", daemons[0].URL)
	assert.True(t, daemons[0].AllowInsecure)
	assert.Equal(t, "unix://"+socketPath, daemons[1].URL)
	assert.Empty(t, daemons[2].URL)
	assert.Equal(t, client.TokenSourceTokenFile, daemons[3].TokenSource, "token_file wins over token_env")
	assert.Equal(t, client.TokenSourceToken, daemons[4].TokenSource, "token wins over token_file")
	assert.Equal(t, "https://daemon.example", daemons[5].URL, "the default port is dropped like kata daemon locate's address")
	assert.Equal(t, "http://[fe80::1%25en0]:7777", daemons[6].URL)
	assert.Equal(t, client.TokenSourceTokenFile, daemons[7].TokenSource, "a blank token is not a selector, as when connecting")
	assert.NotContains(t, fmt.Sprintf("%+v", daemons), "inline-secret")
	assert.NotContains(t, fmt.Sprintf("%+v", daemons), "operator")
	assert.NotContains(t, fmt.Sprintf("%+v", daemons), "password")
	assert.NotContains(t, fmt.Sprintf("%+v", daemons), "query-secret")
}
