package brief

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/commentref"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestBriefUnavailableAndFindingQueue(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	client, err := kataclient.NewWithHTTPClient(server.URL, server.Client())
	require.NoError(t, err)
	packet := New()
	require.NoError(t, packet.AddLink(t.Context(), client, "parent", "example#abcd", "missing", nil))
	require.Equal(t, []Issue{{Kind: "parent", Ref: "example#abcd", Status: "unavailable"}}, packet.Issues)
	packet.AddComment("root", nil, nil)
	packet.AddComment("reply", &commentref.Link{Kind: "reply"}, nil)
	packet.AddComment("confirmed", nil, []commentref.Link{{Kind: "confirm"}})
	packet.AddComment("accepted", nil, []commentref.Link{{Kind: "accept_risk"}})
	packet.AddComment("plain-reply", nil, []commentref.Link{{Kind: "reply"}})
	require.Equal(t, []string{"root", "plain-reply"}, packet.Findings)
}
