package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateCheckCommandUsesPOSIXShell(t *testing.T) {
	root := t.TempDir()
	cmd := generateCheckCommand(t.Context(), root, "/bin/sh")
	require.NotNil(t, cmd)
	assert.Equal(t, []string{"/bin/sh", "scripts/generate-icons.sh", "--check"}, cmd.Args)
	assert.Equal(t, root, cmd.Dir)
}