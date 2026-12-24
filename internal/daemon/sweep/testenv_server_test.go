package sweep_test

import (
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/testenv"
)

func init() {
	testenv.NewServer = func(cfg httpd.Config) *httpd.Server {
		return httpd.New(cfg, func(huma.API, *http.ServeMux, httpd.Config) {})
	}
}
