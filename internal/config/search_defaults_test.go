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
		{name: "with embeddings", text: "[search]\ndefault_status = 'open'\n[search.embeddings]\nmodel = 'example-model'", want: "open"},
		{name: "unknown key", text: "[search]\ndefault_stat = 'open'", wantErr: "search.default_stat"},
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
