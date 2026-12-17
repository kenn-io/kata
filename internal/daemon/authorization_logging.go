package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"go.kenn.io/kata/internal/api"
)

type authorizationLoggerKey struct{}

func withAuthorizationLogger(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authorizationLoggerKey{}, logger)))
	})
}

func logAuthorizationError(r *http.Request, operation string, err error) {
	if r.Context().Err() != nil || errors.Is(err, context.Canceled) {
		return
	}
	logger, _ := r.Context().Value(authorizationLoggerKey{}).(*slog.Logger)
	if logger == nil {
		logger = slog.Default()
	}
	logger.ErrorContext(r.Context(), "authorization failed", "operation", operation, "method", r.Method, "path", r.URL.Path, "error", err)
}

func writeAuthorizationInternalError(w http.ResponseWriter, r *http.Request, operation string, err error) {
	logAuthorizationError(r, operation, err)
	api.WriteEnvelope(w, http.StatusInternalServerError, "internal", "internal error")
}
