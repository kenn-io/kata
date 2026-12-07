package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
)

func TestReadSearchDefaultStatus(t *testing.T) {
	cases := []struct {
		name, text string
		want       string
		wantErr    string
		missing    bool
	}{
		{name: "missing file", missing: true},
		{name: "unset", text: "[search]"},
		{name: "open", text: "[search]\ndefault_status = 'open'", want: "open"},
		{name: "closed", text: "[search]\ndefault_status = 'closed'", want: "closed"},
		{name: "all", text: "[search]\ndefault_status = 'all'", want: "all"},
		{name: "bogus", text: "[search]\ndefault_status = 'bogus'", wantErr: "search.default_status must be open, closed or all"},
		{name: "empty", text: "[search]\ndefault_status = ''", wantErr: "search.default_status must be open, closed or all"},
		{name: "with embeddings", text: "[search]\ndefault_status = 'open'\n[search.embeddings]\nmodel = 'example-model'", want: "open"},
		{name: "integer", text: "[search]\ndefault_status = 1", wantErr: "search.default_status must be open, closed or all"},
		{name: "array", text: "[search]\ndefault_status = ['open']", wantErr: "search.default_status must be open, closed or all"},
		{name: "stale embeddings key", text: "[search]\ndefault_status = 'open'\n[search.embeddings]\nbogus_key = true", want: "open"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			if !tc.missing {
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.text), 0o600))
			}
			got, err := config.ReadSearchDefaultStatus()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestSearchDefaultStatusDoesNotBreakDaemonOrAuthReaders(t *testing.T) {
	for _, value := range []string{"1", "['open']", "'open'", "'bogus'", "{ x = 1 }"} {
		t.Run(value, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[auth]\ntoken = 'client-token'\n[search]\ndefault_status = "+value+"\n"), 0o600))

			auth, err := config.ReadAuthConfig()
			require.NoError(t, err)
			assert.Equal(t, "client-token", auth.Token)
			_, err = config.ReadDaemonConfig()
			require.NoError(t, err)
			_, err = config.ReadSearchConfig()
			require.NoError(t, err)
		})
	}
}
