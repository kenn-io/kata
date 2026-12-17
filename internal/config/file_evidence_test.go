package config

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFileEvidenceConfigValidate(t *testing.T) {
	abs := t.TempDir()
	assert.NoError(t, FileEvidenceConfig{
		Sources: map[string]FileEvidenceSource{
			"docs_1": {Root: abs, SHA256: true},
		},
	}.Validate())

	for name, cfg := range map[string]FileEvidenceConfig{
		"empty root":    {Sources: map[string]FileEvidenceSource{"docs": {}}},
		"relative root": {Sources: map[string]FileEvidenceSource{"docs": {Root: filepath.Join("rel", "dir")}}},
		"invalid alias": {Sources: map[string]FileEvidenceSource{"bad alias": {Root: abs}}},
		"leading dash":  {Sources: map[string]FileEvidenceSource{"-docs": {Root: abs}}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Error(t, cfg.Validate())
		})
	}
}

func TestFileEvidenceRemoteGrant(t *testing.T) {
	const grant = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	for _, tc := range []struct {
		url, project, root string
		valid              bool
	}{
		{"https://resolver.example/read", grant, "", true},
		{"http://127.0.0.1:9888", grant, "", true},
		{"http://resolver.example", grant, "", false},
		{"https://resolver.example?token=secret", grant, "", false},
		{"https://a:b@resolver.example", grant, "", false},
		{"https://resolver.example", "", "", false},
		{"https://resolver.example", "project-name", "", false},
		{"https://resolver.example", grant, t.TempDir(), false},
		{"", grant, t.TempDir(), false},
	} {
		var c FileEvidenceConfig
		_, err := toml.Decode(fmt.Sprintf("[sources.docs]\nresolver_url=%q\nproject_uids=[%q]\nroot=%q", tc.url, tc.project, tc.root), &c)
		require.NoError(t, err)
		assert.Equal(t, tc.valid, c.Validate() == nil, "%+v", tc)
	}
}
