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
	writeDaemonCatalog(t, home, `[[daemon]]
name = "creds"
url = "HTTPS://operator:password@Daemon.Example:7443/path?token=query-secret#frag"
allow_insecure = true

[[daemon]]
name = "sock"
url = "unix:///run/example/kata.sock"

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
`)

	daemons, err := client.DaemonCatalog()
	require.NoError(t, err)
	require.Len(t, daemons, 5)
	assert.Equal(t, "https://daemon.example:7443", daemons[0].URL)
	assert.True(t, daemons[0].AllowInsecure)
	assert.Equal(t, "unix:///run/example/kata.sock", daemons[1].URL)
	assert.Empty(t, daemons[2].URL)
	assert.Equal(t, client.TokenSourceTokenFile, daemons[3].TokenSource, "token_file wins over token_env")
	assert.Equal(t, client.TokenSourceToken, daemons[4].TokenSource, "token wins over token_file")
	assert.NotContains(t, fmt.Sprintf("%+v", daemons), "inline-secret")
	assert.NotContains(t, fmt.Sprintf("%+v", daemons), "operator")
	assert.NotContains(t, fmt.Sprintf("%+v", daemons), "password")
	assert.NotContains(t, fmt.Sprintf("%+v", daemons), "query-secret")
}
