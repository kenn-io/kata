package mcpserver

import (
	"context"
	"net"
	"net/http"
	"sync/atomic"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/reminderssync"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestHTTPHandlerHostPolicy(t *testing.T) {
	_, client := newRecordingDaemon(t)
	server, err := New(Options{Client: client, Scope: boundTestScope(t), Actor: "example-agent", Version: "test", Events: true})
	require.NoError(t, err)
	selector := func(*http.Request) *sdkmcp.Server { return server }
	for disable, want := range map[bool]int{false: http.StatusForbidden, true: http.StatusOK} {
		request := currentRequest("server/discover", "", eventsRPC("server/discover", ""))
		request = request.WithContext(context.WithValue(t.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 7777}))
		request.Host = "daemon.example"
		recorder, _ := serve(NewHTTPHandler(selector, selector, HTTPOptions{DisableLocalhostProtection: disable}), request)
		require.Equal(t, want, recorder.Code, recorder.Body.String())
	}
}

type mcpRemindersFixture struct{ calls atomic.Int32 }

func (f *mcpRemindersFixture) AuthorizeAndLists(context.Context) ([]reminderssync.List, error) {
	f.calls.Add(1)
	return []reminderssync.List{{ID: "list-1", Name: "Work"}}, nil
}

func (f *mcpRemindersFixture) ForRun(context.Context, reminderssync.Config) (reminderssync.Session, error) {
	f.calls.Add(1)
	return nil, context.Canceled
}

func TestHTTPMCPRemindersSetupStaysLocal(t *testing.T) {
	fixture := &mcpRemindersFixture{}
	env := testenv.New(t, func(cfg *httpd.Config) { cfg.RemindersSyncFetcher = fixture })
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	client, err := kataclient.NewWithHTTPClient(env.URL, env.HTTP)
	require.NoError(t, err)
	server, err := New(Options{Client: client, Scope: NewAllScope(), Actor: "example-agent", Version: "test", StartupSections: []string{"sync"}})
	require.NoError(t, err)
	selector := func(*http.Request) *sdkmcp.Server { return server }
	handler := NewHTTPHandler(selector, selector, HTTPOptions{})
	request := currentRequest("tools/call", "kata_sync_update", eventsRPC("tools/call", `"name":"kata_sync_update","arguments":{"project":"spoke-project","provider":" Apple-Reminders ","action":"enable","config":{"list_name":"Work"}}`))
	recorder, wire := serve(handler, request)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Zero(t, fixture.calls.Load())
	result, ok := wire["result"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, true, result["isError"])
	require.Contains(t, result["content"].([]any)[0].(map[string]any)["text"], "enable Apple Reminders locally")
}
