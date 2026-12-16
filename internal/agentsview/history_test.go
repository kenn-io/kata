package agentsview

import (
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"testing"
)

func TestCloseHistoryFormerURL(t *testing.T) {
	s, err := NewService(config.ResolvedAgentsView{URL: "https://new.example", BrowserURL: "https://new.example/archive", FormerURLs: []string{"https://old.example/base"}}, false)
	require.NoError(t, err)
	tests := []struct{ input, want string }{
		{`{"transcript":{"agent":"pi","session_id":"session-1","url":"https://old.example/base/sessions/pi/session-1"}}`, `https://new.example/archive/sessions/pi/session-1`},
		{`{"transcript":{"agent":"pi","session_id":"session-1","url":"https://old.example/base-other/sessions/pi/session-1"}}`, `https://old.example/base-other/sessions/pi/session-1`},
		{`{"transcript":{"agent":"pi","session_id":"session-1","url":"https://other.example/base/sessions/pi/session-1"}}`, `https://other.example/base/sessions/pi/session-1`},
		{`{"transcript":{"agent":"pi","session_id":"session-1","url":"https://old.example/base/../other/session-1"}}`, `https://old.example/base/../other/session-1`},
		{`{"transcript":{"agent":"pi","session_id":"bad/id","url":"https://old.example/base/sessions/pi/session-1"}}`, `https://old.example/base/sessions/pi/session-1`},
	}
	for _, tc := range tests {
		require.Contains(t, s.RewriteClosePayload(tc.input), tc.want)
	}
}
