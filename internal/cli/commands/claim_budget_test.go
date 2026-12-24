package commands

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
)

// Commands whose daemon request waits on a hub send a budget that outlives the
// daemon's 20 s hub request, so a hub reached on its second address still
// answers the CLI.
func TestHubForwardingCommandsSendBudgetThatOutlivesHubRequest(t *testing.T) {
	t.Setenv("KATA_HTTP_TIMEOUT", "")
	env, dir := realdaemon.SetupCLIEnv(t)
	project, err := env.DB.ProjectByName(t.Context(), "kata")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 1, HubProjectUID: project.UID, Actor: "tester", Enabled: true,
	})
	require.NoError(t, err)
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
	for _, tc := range []struct {
		name, pathSuffix string
		args             []string
	}{
		{"bridge connect", "/federation/bridges", []string{"federation", "bridge", "connect", "--project", "kata", "--hub-daemon", "hub", "--hub-project", "hub-project"}},
		{"bridge disconnect", "/disconnect", []string{"federation", "bridge", "disconnect", "--project", "kata"}},
		{"rebind", "/actions/rebind", []string{"federation", "rebind", "kata", "--hub", "hub"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var budget atomic.Value
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, tc.pathSuffix) {
					budget.Store(r.Header.Get(api.RequestTimeoutHeader))
				}
				proxy.ServeHTTP(w, r)
			}))
			t.Cleanup(front.Close)
			proxied := *env
			proxied.URL = front.URL

			out, cliErr := realdaemon.RunCLICapture(t, &proxied, dir, tc.args...)

			raw, _ := budget.Load().(string)
			ms, err := strconv.ParseInt(raw, 10, 64)
			require.NoError(t, err, "header %q; output: %s; error: %v", raw, out, cliErr)
			assert.Greater(t, ms, int64(20_000))
			assert.LessOrEqual(t, ms, int64(25_000))
		})
	}
}
