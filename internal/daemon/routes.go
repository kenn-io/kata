package daemon

import (
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/daemon/attachmentapi"
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/cronapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/projectapi"
	"go.kenn.io/kata/internal/daemon/syncapi"
)

// NewServer builds a daemon server that serves every route.
func NewServer(cfg httpd.Config) *httpd.Server {
	return httpd.New(cfg, registerRoutes)
}

func registerRoutes(humaAPI huma.API, mux *http.ServeMux, cfg httpd.Config) {
	registerHealthHandlers(humaAPI, cfg)
	registerLocalEmbeddingsHandlers(humaAPI, cfg)
	registerDaemonSettingsHandlers(humaAPI, cfg)
	registerDoctorHandlers(humaAPI, cfg)
	registerTelemetryHandlers(humaAPI, cfg)
	registerOpenAPIYAML(mux, cfg.HostAccess)
	for _, register := range []httpd.RegisterRoutes{
		projectapi.Register,
		registerIssueRoutes,
		claimapi.Register,
		attachmentapi.Register,
		registerEventRoutes,
		cronapi.Register,
		registerFederationRoutes,
		syncapi.Register,
		registerWebRoutes,
	} {
		register(humaAPI, mux, cfg)
	}
}

func registerOpenAPIYAML(mux *http.ServeMux, hostAccess httpd.HostAccessController) {
	mux.HandleFunc(http.MethodGet+" /openapi.yaml", func(w http.ResponseWriter, r *http.Request) {
		if !httpd.AuthorizeHostHTTP(w, r, hostAccess, httpd.HostOperation{
			ID: "openAPI", Method: http.MethodGet, Path: "/openapi.yaml",
			PathParams: map[string]string{},
		}) {
			return
		}
		out, err := OpenAPIYAML()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/openapi+yaml")
		_, _ = w.Write(out)
	})
}
