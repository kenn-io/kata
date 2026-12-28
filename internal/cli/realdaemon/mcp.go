package realdaemon

import (
	"fmt"
	"net/http"

	"go.kenn.io/kata/internal/daemon/httpd"
)

// ServeMCPTestHealth answers a health check like a current daemon and reports
// whether the request was one.
func ServeMCPTestHealth(writer http.ResponseWriter, request *http.Request) bool {
	if request.URL.Path != "/api/v1/health" {
		return false
	}
	writer.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(writer, `{"ok":true,"api_schema_version":%q}`, httpd.APISchemaVersion)
	return true
}
