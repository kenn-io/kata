package cli

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
)

func TestLazyEventTranscriptPolicy(t *testing.T) {
	t.Setenv("KATA_TRANSCRIPT_AGENT", "")
	t.Setenv("KATA_TRANSCRIPT_SESSION_ID", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("CODEX_SESSION_ID", "")
	t.Setenv("EXAMPLE_CUSTOM_SESSION", "custom-session")
	calls := 0
	policy := lazyEventTranscriptPolicy(func() (config.CloseTranscriptConfig, error) {
		calls++
		return config.CloseTranscriptConfig{Mode: config.CloseTranscriptOn, SessionIDEnv: map[string]string{"worker": "EXAMPLE_CUSTOM_SESSION"}}, nil
	})
	require.Zero(t, calls)
	require.Contains(t, policy("kata"), "custom-session")
	require.Contains(t, policy("kata"), "custom-session")
	require.Equal(t, 1, calls)
}
