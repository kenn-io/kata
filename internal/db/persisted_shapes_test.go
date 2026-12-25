package db

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRetainedArtifactBytesAreBounded(t *testing.T) {
	require.NoError(t, ValidateRetainedArtifactBytes([]byte("{}"), []byte("{}")))
	require.Error(t, ValidateRetainedArtifactBytes(nil, []byte("{}")), "an empty manifest is refused")
	require.Error(t, ValidateRetainedArtifactBytes(make([]byte, MaxRetainedArtifactManifestBytes+1), []byte("{}")))
	require.Error(t, ValidateRetainedArtifactBytes([]byte("{}"), make([]byte, MaxRetainedArtifactBytes+1)))
}
