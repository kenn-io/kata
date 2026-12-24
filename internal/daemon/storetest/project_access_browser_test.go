package storetest

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

// R9: identity bootstrap can administer teams/ACLs in the browser, while
// ordinary attributed writes and remote hops stay fenced.
func TestIdentityBrowserAccessAdministration(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		const origin = "http://127.0.0.1:27123"
		auth := config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true}
		now := time.Now()
		manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{Origin: origin, InstanceID: "browseradmin", Writable: true, Updates: "sse", Auth: auth, DB: store, Clock: func() time.Time { return now }})
		require.NoError(t, err)
		issued, err := manager.Login(t.Context(), "bootstrap-test-token", "/kata")
		require.NoError(t, err)
		require.False(t, issued.Writable)
		require.False(t, manager.CanWrite(issued.Principal))
		server := daemon.NewServer(httpd.Config{DB: store, Auth: auth, WebSessions: manager})
		t.Cleanup(func() { require.NoError(t, server.Close()) })
		handler, err := server.HandlerFor(httpd.ListenerPolicy{Kind: httpd.ListenerBrowser, Origin: origin, RequireBrowserSession: true})
		require.NoError(t, err)
		request := func(method, path, body, csrf, requestOrigin string) *httptest.ResponseRecorder {
			req := httptest.NewRequestWithContext(t.Context(), method, origin+path, strings.NewReader(body))
			req.RemoteAddr = "127.0.0.1:40123"
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", requestOrigin)
			req.Header.Set("X-Kata-Web-Session", issued.Session)
			req.Header.Set("X-Kata-CSRF", csrf)
			req.AddCookie(manager.Cookie(issued.Cookie))
			req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, net.Addr(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 27123})))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			return response
		}
		for _, invalid := range []struct{ csrf, origin string }{{"", origin}, {issued.CSRF, "http://untrusted.example"}} {
			response := request(http.MethodPost, "/api/v1/teams", `{"name":"blocked-team"}`, invalid.csrf, invalid.origin)
			require.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
		}
		response := request(http.MethodPost, "/api/v1/teams", `{"name":"browser-team"}`, issued.CSRF, origin)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var created struct {
			Team db.Team `json:"team"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &created))
		teamPath := "/api/v1/teams/" + created.Team.UID
		response = request(http.MethodPut, teamPath+"/members/member", "", issued.CSRF, origin)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		// The web client percent-encodes the actor, so a slash arrives as %2F
		// inside one route segment.
		response = request(http.MethodPut, teamPath+"/members/example%2Fmember", "", issued.CSRF, origin)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		members, err := store.TeamMembers(t.Context(), created.Team.UID)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"example/member", "member"}, members)
		response = request(http.MethodDelete, teamPath+"/members/example%2Fmember", "", issued.CSRF, origin)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		members, err = store.TeamMembers(t.Context(), created.Team.UID)
		require.NoError(t, err)
		require.Equal(t, []string{"member"}, members)
		cronPath := fmt.Sprintf("/api/v1/projects/%d/cron/access", f.Public.ID)
		response = request(http.MethodPut, cronPath, `{"define":{"mode":"teams","team_uids":[]},"observe":{"mode":"any","team_uids":[]},"revision":0}`, issued.CSRF, origin)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		response = request(http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/capabilities", f.Public.ID), "", "", origin)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var cronCapabilities struct {
			Access db.CronAccess `json:"access"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &cronCapabilities))
		require.Equal(t, db.CronAccess{}, cronCapabilities.Access)
		path := fmt.Sprintf("/api/v1/projects/%d/access", f.Public.ID)
		response = request(http.MethodPut, path, fmt.Sprintf(`{"visibility":"teams","team_uids":[%q]}`, created.Team.UID), issued.CSRF, origin)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		policy, err := store.ProjectAccessPolicy(t.Context(), f.Public.UID)
		require.NoError(t, err)
		require.Equal(t, []string{created.Team.UID}, policy.TeamUIDs)
		response = request(http.MethodGet, "/api/v1/ui/snapshot?view=all-open", "", "", origin)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var snapshot struct {
			Capabilities struct {
				Writable    bool `json:"writable"`
				AccessAdmin bool `json:"access_admin"`
			} `json:"capabilities"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &snapshot))
		require.False(t, snapshot.Capabilities.Writable)
		require.True(t, snapshot.Capabilities.AccessAdmin)
		for _, path := range []string{fmt.Sprintf("/api/v1/projects/%d/issues", f.Public.ID), "/api/v1/federation/enrollments", "/api/v1/ui/proxy/api/v1/teams"} {
			response = request(http.MethodPost, path, `{"title":"forbidden","actor":"forged"}`, issued.CSRF, origin)
			require.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
		}
		response = request(http.MethodPost, "/api/v1/tokens", `{"actor":"example-bot","name":"Build"}`, issued.CSRF, origin)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var token struct {
			Plaintext string `json:"plaintext"`
			Token     struct {
				ID int64 `json:"id"`
			} `json:"token"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &token))
		_, err = manager.Login(t.Context(), token.Plaintext, "/kata")
		require.NoError(t, err)
		response = request(http.MethodPost, fmt.Sprintf("/api/v1/tokens/%d/actions/revoke", token.Token.ID), "", issued.CSRF, origin)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		_, err = manager.Login(t.Context(), token.Plaintext, "/kata")
		require.Error(t, err)
		bootstrap := issued
		issued, err = manager.IssueSession(httpd.Principal{Kind: httpd.PrincipalWebLocal}, "/kata")
		require.NoError(t, err)
		response = request(http.MethodPost, "/api/v1/tokens", `{"actor":"blocked"}`, issued.CSRF, origin)
		require.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
		response = request(http.MethodPost, fmt.Sprintf("/api/v1/tokens/%d/actions/revoke", token.Token.ID), "", issued.CSRF, origin)
		require.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
		issued = bootstrap
		response = request(http.MethodDelete, teamPath+"/members/member", "", issued.CSRF, origin)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		response = request(http.MethodDelete, teamPath, "", issued.CSRF, origin)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		now = now.Add(25 * time.Hour)
		response = request(http.MethodPost, "/api/v1/teams", `{"name":"expired-team"}`, issued.CSRF, origin)
		require.Equal(t, http.StatusUnauthorized, response.Code, response.Body.String())
	})
}
