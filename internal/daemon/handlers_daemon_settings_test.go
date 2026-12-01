package daemon

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
)

type daemonSettingsFixture struct {
	saves   int
	saveErr error
}

func (f *daemonSettingsFixture) Status(context.Context) (api.DaemonSettings, error) {
	return api.DaemonSettings{Timezone: "UTC"}, nil
}
func (f *daemonSettingsFixture) Save(_ context.Context, in api.DaemonSettingsInput) (api.DaemonSettings, error) {
	f.saves++
	if f.saveErr != nil {
		return api.DaemonSettings{}, f.saveErr
	}
	return api.DaemonSettings{Timezone: *in.Timezone}, nil
}

func TestDaemonSettingsSaveErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		body   string
	}{
		{"folder", api.NewError(422, "validation", "backup folder must be absolute", "", map[string]any{"field": "backup.dir"}), 422, `"field":"backup.dir"`},
		{"apply failure", errors.New("apply failed"), 500, `"code":"internal"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			registerDaemonSettingsHandlers(humago.New(mux, huma.DefaultConfig("test", "1")), ServerConfig{DaemonSettings: &daemonSettingsFixture{saveErr: tc.err}})
			req := httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: PrincipalWebLocal}), http.MethodPut, "/api/v1/daemon/settings", strings.NewReader(`{"backup":{"dir":"/example","interval":"24h"}}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), tc.body)
		})
	}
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
		{"owner", &daemonSettingsFixture{}, PrincipalWebLocal, false, 200},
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
			if tc.want == http.StatusOK {
				require.Contains(t, rec.Body.String(), `"timezone":"UTC"`, "the response carries the applied settings")
			}
			get := httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: tc.kind}), http.MethodGet, "/api/v1/daemon/settings", nil)
			status := httptest.NewRecorder()
			mux.ServeHTTP(status, get)
			require.Equal(t, tc.want, status.Code, status.Body.String())
			require.Equal(t, tc.want == http.StatusOK, effectiveUIPolicy(get.Context(), cfg, false).Capabilities.DaemonSettings)
			if tc.fixture != nil {
				if tc.want == http.StatusOK {
					require.Equal(t, 1, tc.fixture.saves)
				} else {
					require.Zero(t, tc.fixture.saves)
				}
			}
		})
	}
}
