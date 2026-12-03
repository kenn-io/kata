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
	saves     int
	saveErr   error
	savedZone string
}

func (f *daemonSettingsFixture) Status(context.Context) (api.DaemonSettings, error) {
	return api.DaemonSettings{Timezone: "UTC"}, nil
}
func (f *daemonSettingsFixture) Save(_ context.Context, in api.DaemonSettingsInput) (api.DaemonSettings, error) {
	f.saves++
	if f.saveErr != nil {
		return api.DaemonSettings{}, f.saveErr
	}
	if in.Timezone != nil {
		return api.DaemonSettings{Timezone: *in.Timezone}, nil
	}
	return api.DaemonSettings{Timezone: f.savedZone}, nil
}

func TestDaemonSettingsBackupSaveRefreshesChangedTimezone(t *testing.T) {
	b := NewEventBroadcaster()
	first := b.Subscribe(SubFilter{})
	defer first.Unsub()
	second := b.Subscribe(SubFilter{ProjectID: 1})
	defer second.Unsub()
	mux := http.NewServeMux()
	registerDaemonSettingsHandlers(humago.New(mux, huma.DefaultConfig("test", "1")), ServerConfig{DaemonSettings: &daemonSettingsFixture{savedZone: "Europe/Paris"}, Broadcaster: b})
	req := httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: PrincipalWebLocal}), http.MethodPut, "/api/v1/daemon/settings", strings.NewReader(`{"backup":{"dir":"","interval":""}}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, ch := range []<-chan StreamMsg{first.Ch, second.Ch} {
		select {
		case msg := <-ch:
			require.Equal(t, StreamKindReset, msg.Kind)
		default:
			t.Fatal("applied timezone did not refresh the subscriber")
		}
	}
}

func TestDaemonSettingsAdministration(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fixture *daemonSettingsFixture
		kind    PrincipalKind
		want    int
		body    string
	}{
		{"unavailable", nil, PrincipalWebLocal, 404, ""},
		{"owner", &daemonSettingsFixture{}, PrincipalWebLocal, 200, ""},
		{"member", &daemonSettingsFixture{}, PrincipalDBToken, 403, ""},
		{"folder", &daemonSettingsFixture{saveErr: api.NewError(422, "validation", "backup folder must be absolute", "", map[string]any{"field": "backup.dir"})}, PrincipalWebLocal, 422, `"field":"backup.dir"`},
		{"apply failure", &daemonSettingsFixture{saveErr: errors.New("apply failed")}, PrincipalWebLocal, 500, `"code":"internal"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			b := NewEventBroadcaster()
			sub := b.Subscribe(SubFilter{})
			defer sub.Unsub()
			cfg := ServerConfig{Broadcaster: b}
			if tc.fixture != nil {
				cfg.DaemonSettings = tc.fixture
			}
			registerDaemonSettingsHandlers(humago.New(mux, huma.DefaultConfig("test", "1")), cfg)
			req := httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: tc.kind}), http.MethodPut, "/api/v1/daemon/settings", strings.NewReader(`{"timezone":"UTC"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			require.Equal(t, tc.want, rec.Code, rec.Body.String())
			if tc.body != "" {
				require.Contains(t, rec.Body.String(), tc.body)
			}
			if tc.want == http.StatusOK {
				require.Contains(t, rec.Body.String(), `"timezone":"UTC"`, "the response carries the applied settings")
				select {
				case msg := <-sub.Ch:
					require.Equal(t, StreamKindReset, msg.Kind)
				default:
					t.Fatal("timezone save did not refresh the subscriber")
				}
			}
			get := httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: tc.kind}), http.MethodGet, "/api/v1/daemon/settings", nil)
			status := httptest.NewRecorder()
			mux.ServeHTTP(status, get)
			getStatus := tc.want
			if tc.body != "" {
				getStatus = http.StatusOK
			}
			require.Equal(t, getStatus, status.Code, status.Body.String())
			if tc.fixture != nil {
				if tc.want == http.StatusOK || tc.body != "" {
					require.Equal(t, 1, tc.fixture.saves)
				} else {
					require.Zero(t, tc.fixture.saves)
				}
			}
		})
	}
}
