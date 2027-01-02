package config_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
)

func readConfigTOML(t *testing.T, body string) (*config.DaemonConfig, error) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0600))
	return config.ReadDaemonConfig()
}
func TestDocbankConfig(t *testing.T) {
	cfg, err := readConfigTOML(t, `[docbank]
url="https://docbank.example"
api_key="test-key"
`)
	require.NoError(t, err)
	require.True(t, cfg.Docbank.Enabled())
	require.Equal(t, "/kata", cfg.Docbank.Folder)
	for _, u := range []string{"http://localhost:9000", "http://127.0.0.1:9000", "http://[::1]:9000", "https://docbank.example/prefix"} {
		_, err = readConfigTOML(t, fmt.Sprintf("[docbank]\nurl=%q\napi_key=\"test-key\"\n", u))
		require.NoError(t, err)
	}
	for _, u := range []string{"http://docbank.example"} {
		_, err = readConfigTOML(t, fmt.Sprintf("[docbank]\nurl=%q\napi_key=\"test-key\"\n", u))
		require.Error(t, err, u)
	}
	for _, extra := range []string{"api_key=\"\"", "api_key=\"test-key\"\nfolder=\"relative\"", "api_key=\"test-key\"\nfolder=\"/a/../b\""} {
		_, err = readConfigTOML(t, "[docbank]\nurl=\"https://docbank.example\"\n"+extra)
		require.Error(t, err, extra)
	}
}
func TestDocbankConfigTrustedPrivateNetwork(t *testing.T) {
	for _, u := range []string{"http://docbank:8485", "http://10.0.0.5:8485"} {
		cfg, err := readConfigTOML(t, fmt.Sprintf("[docbank]\nurl=%q\napi_key=\"test-key\"\ntrust_private_network=true\n", u))
		require.NoError(t, err, u)
		require.Equal(t, u, cfg.Docbank.URL)

		_, err = readConfigTOML(t, fmt.Sprintf("[docbank]\nurl=%q\napi_key=\"test-key\"\n", u))
		require.ErrorIs(t, err, config.ErrDocbankPlainHTTP, "plain HTTP off loopback stays refused without the opt-in: %s", u)
		require.EqualError(t, err, "docbank.url requires HTTPS except on loopback, or on a trusted private network with docbank.trust_private_network = true")
	}
	_, err := readConfigTOML(t, "[docbank]\nurl=\"http://8.8.8.8:8485\"\napi_key=\"test-key\"\ntrust_private_network=true\n")
	require.ErrorIs(t, err, config.ErrDocbankPlainHTTP, "the opt-in never admits a public address")
	require.EqualError(t, err, "docbank.url requires HTTPS except on loopback, or on a trusted private network with docbank.trust_private_network = true")
}
func TestDocbankLocalConfig(t *testing.T) {
	cfg, err := readConfigTOML(t, "[docbank]\nlocal=true\n")
	require.NoError(t, err, "the local Docbank publishes its own key")
	require.True(t, cfg.Docbank.Enabled())
	require.True(t, cfg.Docbank.UsesLocal())
	require.Empty(t, cfg.Docbank.Home)
	require.Equal(t, "/kata", cfg.Docbank.Folder)

	teamVault := filepath.Join(t.TempDir(), "team-docbank")
	cfg, err = readConfigTOML(t, fmt.Sprintf("[docbank]\nlocal=true\nhome=%q\n", teamVault+string(filepath.Separator)))
	require.NoError(t, err)
	require.True(t, cfg.Docbank.UsesLocal())
	require.Equal(t, teamVault, cfg.Docbank.Home)

	userHome, err := os.UserHomeDir()
	require.NoError(t, err)
	cfg, err = readConfigTOML(t, "[docbank]\nlocal=true\nhome=\"~/team-docbank\"\n")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(userHome, "team-docbank"), cfg.Docbank.Home)

	for _, tc := range []struct {
		name, body, wantErr string
	}{
		{"blank home", "[docbank]\nlocal=true\nhome=\"   \"\n", "docbank.home must not be blank"},
		{"home without local", fmt.Sprintf("[docbank]\nhome=%q\n", teamVault), "docbank.home requires docbank.local = true"},
		{"relative home", "[docbank]\nlocal=true\nhome=\"team-docbank\"\n", "docbank.home must be an absolute path or start with ~/"},
		{"control char in home", fmt.Sprintf("[docbank]\nlocal=true\nhome=%q\n", teamVault+"\n"), "docbank.home must not contain control characters"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readConfigTOML(t, tc.body)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}

	t.Setenv("KATA_DOCBANK_URL", "https://docbank.example")
	cfg, err = readConfigTOML(t, fmt.Sprintf("[docbank]\nlocal=true\nhome=%q\napi_key=\"test-key\"\n", teamVault))
	require.NoError(t, err)
	require.False(t, cfg.Docbank.UsesLocal(), "a configured url selects that Docbank instead")
}
func TestDocbankConfigDefersKeyResolution(t *testing.T) {
	t.Setenv("DOCBANK_MISSING_TEST_KEY", "")
	missingFile := filepath.Join(t.TempDir(), "missing-key")
	for name, source := range map[string]string{
		"environment": `api_key_env="DOCBANK_MISSING_TEST_KEY"`,
		"file":        fmt.Sprintf("api_key_file=%q", missingFile),
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := readConfigTOML(t, "[docbank]\nurl=\"https://docbank.example\"\n"+source)
			require.NoError(t, err, "unavailable request credentials must not break unrelated config reads")
			_, err = cfg.Docbank.ResolveKey()
			require.Error(t, err, "the configured secret source is resolved when Docbank is used")
		})
	}

	file := filepath.Join(t.TempDir(), "key")
	writePrivateCredentialFixture(t, file, []byte("first"))
	cfg, err := readConfigTOML(t, fmt.Sprintf("[docbank]\nurl=\"https://docbank.example\"\napi_key_file=%q", file))
	require.NoError(t, err)
	key, err := cfg.Docbank.ResolveKey()
	require.NoError(t, err)
	require.Equal(t, "first", key)
	require.NoError(t, os.WriteFile(file, []byte("rotated"), 0600))
	key, err = cfg.Docbank.ResolveKey()
	require.NoError(t, err)
	require.Equal(t, "rotated", key)
}
