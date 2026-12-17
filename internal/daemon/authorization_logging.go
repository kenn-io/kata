package daemon

import (
	"log/slog"
	"net/http"
)

func logAuthorizationError(r *http.Request, operation string, err error) {
	slog.ErrorContext(r.Context(), "authorization failed", "operation", operation, "method", r.Method, "path", r.URL.Path, "error", err)
}
