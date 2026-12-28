package storetest

import (
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
)

func TestRequestProjectScopeRejectsMalformedLimits(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		for _, limit := range []string{"", " ", ",", f.Public.UID + ",", "invalid", "id:0", "id:-1", "id:missing", "[]", "null", "[null]", daemontest.RequestScopeValue(t, "invalid"), daemontest.RequestScopeValue(t, "id:0"), daemontest.RequestScopeValue(t, f.Public.UID) + "," + daemontest.RequestScopeValue(t, f.Private.UID)} {
			t.Run(fmt.Sprintf("%q", limit), func(t *testing.T) {
				status, _, _ := f.Request(t, http.MethodGet, "/api/v1/projects", "admin", nil, map[string]string{daemontest.RequestProjectScopeHeader: limit})
				require.Equal(t, http.StatusBadRequest, status)
			})
		}
	})
}
func TestRequestProjectScopeOnlyNarrowsAuthority(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		for _, tc := range []struct {
			actor, limit    string
			visible, hidden db.Project
		}{
			{"admin", daemontest.RequestScopeValue(t, f.Public.UID), f.Public, f.Private},
			{"admin", daemontest.RequestScopeValue(t, fmt.Sprintf("id:%d", f.Public.ID)), f.Public, f.Private},
			{"nonmember", daemontest.RequestScopeValue(t, f.Private.UID), db.Project{}, f.Private},
		} {
			t.Run(tc.actor+tc.limit, func(t *testing.T) {
				status, _, raw := f.Request(t, http.MethodGet, "/api/v1/projects", tc.actor, nil, map[string]string{daemontest.RequestProjectScopeHeader: tc.limit})
				require.Equal(t, http.StatusOK, status, string(raw))
				require.NotContains(t, string(raw), tc.hidden.UID)
				if tc.visible.ID > 0 {
					require.Contains(t, string(raw), tc.visible.UID)
				} else {
					require.NotContains(t, string(raw), f.Public.UID)
				}
			})
		}
	})
}

func TestRequestProjectScopeIntersectsStackedLimits(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.Server.URL+"/api/v1/projects", nil)
		require.NoError(t, err)
		request.Header.Set("Authorization", "Bearer bootstrap-test-token")
		request.Header.Add(daemontest.RequestProjectScopeHeader, daemontest.RequestScopeValue(t, f.Public.UID))
		request.Header.Add(daemontest.RequestProjectScopeHeader, daemontest.RequestScopeValue(t, f.Private.UID, f.Public.UID))
		response, err := f.Server.Client().Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		raw, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
		require.Contains(t, string(raw), f.Public.UID)
		require.NotContains(t, string(raw), f.Private.UID)
	})
}
