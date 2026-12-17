package agentsview

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/transcript"
)

func TestCloseHistoryFormerURL(t *testing.T) {
	s, err := NewService(config.ResolvedAgentsView{URL: "https://new.example", BrowserURL: "https://new.example/archive", FormerURLs: []string{"https://old.example/base"}}, false)
	require.NoError(t, err)
	tests := []struct{ url, want string }{
		{"https://old.example/base/sessions/pi/session-1", "https://new.example/archive/sessions/pi/session-1"},
		{"https://old.example/base/team-b/sessions/pi/session-1", "https://old.example/base/team-b/sessions/pi/session-1"},
		{"https://old.example/base-other/sessions/pi/session-1", "https://old.example/base-other/sessions/pi/session-1"},
		{"https://other.example/base/sessions/pi/session-1", "https://other.example/base/sessions/pi/session-1"},
		{"https://old.example/base/../other/session-1", "https://old.example/base/../other/session-1"},
		{"https://old.example/base?token=example", "https://old.example/base?token=example"},
	}
	for _, tc := range tests {
		input := fmt.Sprintf(`{"transcript":{"agent":"pi","session_id":"session-1","url":%q}}`, tc.url)
		want := tc.want
		if want == tc.url {
			want = ""
		}
		require.Equal(t, want, s.CloseHistoryURL(input))
	}
	invalid := `{"transcript":{"agent":"pi","session_id":"bad/id","url":"https://old.example/base/sessions/pi/session-1"}}`
	require.Empty(t, s.CloseHistoryURL(invalid))
}

func TestCloseHistoryProducedEscapedBase(t *testing.T) {
	base := "https://old.example/%2e%2e/archive"
	ref := transcript.Transcript{Agent: "pi", SessionID: "session-1"}
	old, err := ref.Link(base)
	require.NoError(t, err)
	svc, err := NewService(config.ResolvedAgentsView{BrowserURL: "https://new.example", FormerURLs: []string{"https://old.example", base}}, false)
	require.NoError(t, err)
	input := fmt.Sprintf(`{"extra":{"value":true},"transcript":{"agent":"pi","session_id":"session-1","url":%q,"extra":"retained"}}`, old)
	require.Equal(t, "https://new.example/sessions/pi/session-1", svc.CloseHistoryURL(input))
	escaped := `{"transcript":{"agent":"pi","session_id":"session-1","url":"https://old.example/base%2Fchild/sessions/pi/session-1"}}`
	svc, err = NewService(config.ResolvedAgentsView{BrowserURL: "https://new.example", FormerURLs: []string{"https://old.example/base/child"}}, false)
	require.NoError(t, err)
	require.Empty(t, svc.CloseHistoryURL(escaped))
}

func TestCloseHistoryEquivalentEscapes(t *testing.T) {
	svc, err := NewService(config.ResolvedAgentsView{BrowserURL: "https://new.example", FormerURLs: []string{"https://old.example/%7e"}}, false)
	require.NoError(t, err)
	input := `{"transcript":{"agent":"pi","session_id":"session-1","url":"https://old.example/%7E/sessions/pi/session-1"}}`
	require.Equal(t, "https://new.example/sessions/pi/session-1", svc.CloseHistoryURL(input))
}

func TestCloseHistoryClaudeWithSeveralFormerBases(t *testing.T) {
	svc, err := NewService(config.ResolvedAgentsView{
		BrowserURL: "https://new.example/sessions/%2F",
		FormerURLs: []string{"https://old.example", "https://old.example/base", "https://old.example/base/team"},
	}, false)
	require.NoError(t, err)
	input := `{"transcript":{"agent":"claude","session_id":"01234567-89ab-cdef-0123-456789abcdef","url":"https://old.example/base/team/sessions/01234567-89ab-cdef-0123-456789abcdef"}}`
	require.Equal(t, "https://new.example/sessions/%2F/sessions/01234567-89ab-cdef-0123-456789abcdef", svc.CloseHistoryURL(input))
}
