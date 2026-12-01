package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
)

type daemonSettingsFixture struct{ saves int }

func (f *daemonSettingsFixture) Status(context.Context) (api.DaemonSettings, error) {
	return api.DaemonSettings{CanChange: true}, nil
}
func (f *daemonSettingsFixture) Save(context.Context, api.DaemonSettingsInput) error {
	f.saves++
	return nil
}

func TestDaemonSettingsAdministration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fixture  *daemonSettingsFixture
		kind     PrincipalKind
		readonly bool
		want     int
	}{
		{"unavailable", nil, PrincipalWebLocal, false, 404},
		{"owner", &daemonSettingsFixture{}, PrincipalWebLocal, false, 202},
		{"member", &daemonSettingsFixture{}, PrincipalDBToken, false, 403},
		{"read only", &daemonSettingsFixture{}, PrincipalWebLocal, true, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			cfg := ServerConfig{InsecureReadonly: tc.readonly}
			if tc.fixture != nil {
				cfg.DaemonSettings = tc.fixture
			}
			registerDaemonSettingsHandlers(humago.New(mux, huma.DefaultConfig("test", "1")), cfg)
			req := httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: tc.kind}), http.MethodPut, "/api/v1/daemon/settings", strings.NewReader(`{"timezone":"UTC"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			require.Equal(t, tc.want, rec.Code, rec.Body.String())
			get := httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: tc.kind}), http.MethodGet, "/api/v1/daemon/settings", nil)
			status := httptest.NewRecorder()
			mux.ServeHTTP(status, get)
			wantStatus := tc.want
			if wantStatus == http.StatusAccepted {
				wantStatus = http.StatusOK
			}
			require.Equal(t, wantStatus, status.Code, status.Body.String())
			require.Equal(t, tc.want == http.StatusAccepted, effectiveUIPolicy(get.Context(), cfg, false).Capabilities.DaemonSettings)
			if tc.fixture != nil {
				if tc.want == 202 {
					require.Equal(t, 1, tc.fixture.saves)
				} else {
					require.Zero(t, tc.fixture.saves)
				}
			}
		})
	}
}
