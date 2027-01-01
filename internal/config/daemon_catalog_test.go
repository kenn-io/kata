package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
)

func TestWebSyncHubs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		daemons []config.CatalogDaemonConfig
		want    []string
	}{
		{"token hub", []config.CatalogDaemonConfig{{Name: "hub", Token: "example-token"}}, nil},
		{"unmapped target", []config.CatalogDaemonConfig{{Name: "hub"}, {Name: "other"}}, []string{"hub"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DaemonConfig{Daemons: tc.daemons, Federation: config.FederationConfig{Projects: []config.FederationProjectConfig{{Hub: "hub"}}}}
			assert.Equal(t, tc.want, cfg.WebSyncHubs())
		})
	}
}

// Catalog credentials obey the same selected-source contract as auth and MCP:
// inline > file > environment, with no fallback from a failed selected source.
func TestCatalogClientTokenSources(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("EXAMPLE_CATALOG_TOKEN", " env-token \n")
	t.Setenv("EXAMPLE_CATALOG_EMPTY", "")
	path := filepath.Join(home, "token")
	writePrivateCredentialFixture(t, path, []byte(" file-token \n"))
	for _, tt := range []struct {
		name, fields, want string
		wantErr            string
	}{
		{"file before env", `token_file = "~/token"` + "\n" + `token_env = "EXAMPLE_CATALOG_TOKEN"`, "file-token", ""},
		{"inline before file and env", `token = " inline-token "` + "\n" + `token_file = "/missing/token"` + "\n" + `token_env = "EXAMPLE_CATALOG_TOKEN"`, "inline-token", ""},
		{"missing file", `token_file = "/missing/token"` + "\n" + `token_env = "EXAMPLE_CATALOG_TOKEN"`, "", "file"},
		{"unset env", `token_env = "EXAMPLE_CATALOG_EMPTY"`, "", "env"},
		{"none", "", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[[daemon]]\nname = 'hub'\nurl = 'https://hub.example'\n"+tt.fields), 0o600))
			cfg, err := config.ReadDaemonConfig()
			require.NoError(t, err, "loading a catalog must not read credentials")
			got, err := cfg.Daemons[0].ClientToken()
			switch tt.wantErr {
			case "env":
				var envErr *config.TokenEnvError
				require.ErrorAs(t, err, &envErr)
				assert.Equal(t, config.TokenEnvError{Daemon: "hub", Env: "EXAMPLE_CATALOG_EMPTY"}, *envErr)
			case "file":
				require.ErrorIs(t, err, config.ErrCredentialSource)
				assert.Contains(t, err.Error(), `daemon "hub"`)
				assert.Empty(t, got)
			default:
				require.NoError(t, err)
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestDaemonCatalogRejectsInvalidTransport(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	for _, fields := range []string{
		`certificate = ""`,
		`certificate = "-----BEGIN PRIVATE KEY-----\nYQ==\n-----END PRIVATE KEY-----"`,
		`certificate = "-----BEGIN CERTIFICATE-----\nYQ==\n-----END CERTIFICATE-----"`,
		`credential_provider = []`,
		`credential_provider = [" "]`,
		`credential_provider = ["helper", "\u0000"]`,
		"credential_provider = ['helper']\ntoken_env = 'EXAMPLE_TOKEN'",
		"credential_provider = ['helper']\ntoken_file = '~/token'",
		"credential_provider = ['helper']\ntoken = 'example'",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[[daemon]]\nname='team'\nurl='https://kata.example.test'\n"+fields), 0o600))
		for _, read := range []func() (*config.DaemonConfig, error){config.ReadDaemonCatalogAndAuthPolicy, config.ReadDaemonConfig} {
			_, err := read()
			require.ErrorContains(t, err, strings.Fields(fields)[0])
		}
	}
}
