package httpd_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/testfix"
)

func TestNewServesOnlyRegisteredRoutesBehindAuth(t *testing.T) {
	srv := httpd.New(httpd.Config{
		DB: testfix.OpenStore(t), Auth: config.AuthConfig{Token: "daemon-token"},
	}, func(humaAPI huma.API, _ *http.ServeMux, _ httpd.Config) {
		huma.Register(humaAPI, huma.Operation{
			OperationID: "listProjects", Method: http.MethodGet, Path: "/api/v1/projects",
		}, func(context.Context, *struct{}) (*struct{}, error) { return nil, nil })
	})
	t.Cleanup(func() { assert.NoError(t, srv.Close()) })

	for _, tc := range []struct {
		name, path, token string
		want              int
	}{
		{"registered route", "/api/v1/projects", "daemon-token", http.StatusNoContent},
		{"registered route without a token", "/api/v1/projects", "", http.StatusUnauthorized},
		{"route that was not registered", "/api/v1/tokens", "daemon-token", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
			if tc.token != "" {
				request.Header.Set("Authorization", "Bearer "+tc.token)
			}
			response := httptest.NewRecorder()
			srv.Handler().ServeHTTP(response, request)
			assert.Equal(t, tc.want, response.Code, response.Body.String())
		})
	}
}
