package mcpcmd

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestMCPServeHTTPPublicIcon(t *testing.T) {
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !realdaemon.ServeMCPTestHealth(w, r) {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(daemon.Close)
	endpoint := startMCPHTTPTestServer(t, daemon.URL)
	session, err := clitest.NewMCPHTTPTestClient().Connect(t.Context(), clitest.NewAuthenticatedMCPHTTPTestTransport(endpoint), nil)
	require.NoError(t, err)
	defer func() { _ = session.Close() }()
	clitest.AssertMCPHTTPPublicIcon(t, http.DefaultClient, endpoint, "", session.InitializeResult().ServerInfo)
	clitest.AssertMCPHTTPFavicon(t, http.DefaultClient, endpoint)
}
