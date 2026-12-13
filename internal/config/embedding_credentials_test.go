package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEmbeddingCredentialResolution(t *testing.T) {
	t.Setenv("EXAMPLE_EMBEDDING_KEY", "env-secret")
	t.Setenv("EXAMPLE_UNSET_KEY", "")
	home := t.TempDir()
	require.NoError(t, os.Chmod(home, 0o700)) //nolint:gosec // G302: a directory needs its execute bit
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Chdir(home)
	path := filepath.Join(home, "embedding.key")
	writePrivateCredentialFixture(t, path, []byte("file-secret\n"))
	for _, tt := range []struct {
		name, inline, file, env, key, source, reason string
		local                                        bool
	}{
		{name: "inline precedence", inline: "inline-secret", file: path, env: "EXAMPLE_EMBEDDING_KEY", key: "inline-secret", source: "inline"},
		{name: "file precedence", file: path, env: "EXAMPLE_EMBEDDING_KEY", key: "file-secret", source: "file"},
		{name: "tilde", file: "~/embedding.key", key: "file-secret", source: "file"},
		{name: "env", env: "EXAMPLE_EMBEDDING_KEY", key: "env-secret", source: "env:EXAMPLE_EMBEDDING_KEY"},
		{name: "missing env", env: "EXAMPLE_UNSET_KEY", source: "env:EXAMPLE_UNSET_KEY", reason: "unset"},
		{name: "missing file does not fall through", file: path + ".missing", env: "EXAMPLE_EMBEDDING_KEY", source: "file", reason: "file is missing"},
		{name: "relative file does not fall through", file: "embedding.key", env: "EXAMPLE_EMBEDDING_KEY", source: "file", reason: "absolute path"},
		{name: "padded file path is trimmed", file: " " + path + " ", key: "file-secret", source: "file"},
		{name: "no source allows keyless providers", source: "none"},
		{name: "local ignores unavailable key file", local: true, file: path + ".missing"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := (EmbeddingsConfig{Local: tt.local, APIKey: tt.inline, APIKeyFile: tt.file, APIKeyEnv: tt.env}).ResolveCredential()
			if c.Key != tt.key || c.Source != tt.source || !strings.Contains(c.Reason, tt.reason) || (tt.reason == "" && c.Reason != "") {
				t.Fatalf("unexpected credential: source=%q reason=%q key matches=%t", c.Source, c.Reason, c.Key == tt.key)
			}
			if strings.Contains(c.Reason, home) || strings.Contains(c.Source, home) {
				t.Fatal("credential exposes the file path")
			}
			if strings.Contains(c.Reason, "secret") {
				t.Fatal("reason contains secret")
			}
		})
	}
}

func TestEmbeddingCredentialFileSafety(t *testing.T) {
	t.Setenv("EXAMPLE_EMBEDDING_KEY", "env-secret")
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700)) //nolint:gosec // G302: a directory needs its execute bit
	path := filepath.Join(dir, "embedding.key")
	for _, tt := range []struct {
		name, contents, reason string
		mode                   os.FileMode
	}{
		{"empty", "\n", "file is empty", 0600},
		{"world readable", "file-secret", "trusted permissions", 0644},
		{"oversized", strings.Repeat("x", (64<<10)+1), "exceeds 64 KiB", 0600},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && tt.mode == 0644 {
				t.Skip("Unix permissions")
			}
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			writePrivateCredentialFixture(t, path, []byte(tt.contents))
			if err := os.Chmod(path, tt.mode); err != nil {
				t.Fatal(err)
			}
			c := (EmbeddingsConfig{APIKeyFile: path, APIKeyEnv: "EXAMPLE_EMBEDDING_KEY"}).ResolveCredential() //nolint:gosec // G101: synthetic environment variable name, not a credential.
			if c.Key != "" || c.Source != "file" || !strings.Contains(c.Reason, tt.reason) {
				t.Fatalf("unexpected reason %q", c.Reason)
			}
			_, _, err := ResolveSecret("", path, "")
			var sourceErr *CredentialSourceError
			require.ErrorAs(t, err, &sourceErr)
			require.Equal(t, "file", sourceErr.Source)
			require.NotContains(t, err.Error(), path)
		})
	}
}

func TestReadDaemonConfigEmbeddingKeyFilePrecedence(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.Chmod(home, 0o700)) //nolint:gosec // G302: a directory needs its execute bit
	t.Setenv("KATA_HOME", home)
	path := filepath.Join(home, "embedding.key")
	writePrivateCredentialFixture(t, path, []byte("file-secret\n"))
	body := fmt.Sprintf("[search.embeddings]\nbase_url = \"https://embedding.example/v1\"\nmodel = \"example-model\"\napi_key = \"inline-secret\"\napi_key_file = %q\napi_key_env = \"EXAMPLE_EMBEDDING_KEY\"\n", path)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadDaemonConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Search.Embeddings.ResolveCredential().Key != "inline-secret" {
		t.Fatal("inline must win")
	}
}
