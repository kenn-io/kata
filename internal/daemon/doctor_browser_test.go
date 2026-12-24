package daemon

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/httpd"
)

func TestDoctorRejectsBrowserAuthorityEvenWithOperatorToken(t *testing.T) {
	for _, kind := range []httpd.PrincipalKind{httpd.PrincipalStaticToken, httpd.PrincipalBootstrap} {
		t.Run(string(kind), func(t *testing.T) {
			mux := http.NewServeMux()
			registerDoctorHandlers(humago.New(mux, huma.DefaultConfig("test", "1")), httpd.Config{})
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/doctor", nil)
			req = req.WithContext(httpd.WithWebSession(t.Context(), httpd.Principal{Kind: kind}))
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, req)
			require.Equal(t, http.StatusForbidden, rr.Code)
		})
	}
}
