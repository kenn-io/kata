package config

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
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
