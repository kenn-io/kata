package daemon

import (
	"log/slog"
	"net/http"

	"go.kenn.io/kata/internal/api"
)

func logAuthorizationError(logger *slog.Logger, r *http.Request, operation string, err error) {
	if api.IsClientCanceled(r.Context(), err) {
		return
	}
	logger.ErrorContext(r.Context(), "authorization failed", "operation", operation, "method", r.Method, "path", r.URL.Path, "error", err)
}

func writeAuthorizationInternalError(logger *slog.Logger, w http.ResponseWriter, r *http.Request, operation string, err error) {
	logAuthorizationError(logger, r, operation, err)
	api.WriteEnvelope(w, http.StatusInternalServerError, "internal", "internal error")
}
