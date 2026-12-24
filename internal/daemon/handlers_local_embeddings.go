package daemon

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
)

// ErrLocalEmbeddingsBusy reports an already active setup job.
var ErrLocalEmbeddingsBusy = errors.New("local embeddings setup is already running")

// ErrLocalEmbeddingsConfigured reports a daemon already running with a provider.
var ErrLocalEmbeddingsConfigured = errors.New("search by meaning is already configured")

// ErrLocalEmbeddingsOff reports a daemon with no active provider.
var ErrLocalEmbeddingsOff = errors.New("search by meaning is already off")

func redactLocalEmbeddingsProvider(snapshot *api.LocalEmbeddingsStatus) {
	snapshot.Endpoint, snapshot.Model, snapshot.Dimensions = "", "", 0
}

func localEmbeddingsProviderVisible(ctx context.Context, insecureReadonly bool) bool {
	return insecureReadonly && httpd.OwnerLocalTransport(ctx) && !httpd.WebSessionAuthenticated(ctx) && httpd.EnsureTokenAdminAllowed(ctx) == nil
}

func registerLocalEmbeddingsHandlers(humaAPI huma.API, cfg httpd.Config) {
	setupStatus := func(ctx context.Context) (api.LocalEmbeddingsStatus, error) {
		if cfg.LocalEmbeddings == nil {
			return api.LocalEmbeddingsStatus{}, api.NewError(404, "not_found", "local embeddings setup is unavailable", "", nil)
		}
		snapshot, err := cfg.LocalEmbeddings.Status(ctx)
		if err != nil {
			return snapshot, httpd.InternalAPIError(err)
		}
		return snapshot, nil
	}
	status := func(ctx context.Context) (*api.LocalEmbeddingsResponse, error) {
		administrator := httpd.LocalEmbeddingsAdministrator(ctx, cfg.InsecureReadonly, cfg.WebSessions)
		providerVisible := administrator || localEmbeddingsProviderVisible(ctx, cfg.InsecureReadonly)
		snapshot, err := setupStatus(ctx)
		if err != nil {
			return nil, err
		}
		if cfg.ReconcilerHealth != nil {
			h := cfg.ReconcilerHealth()
			if h.LastSuccessAt == nil || h.Backlog > 0 || h.LastError != "" {
				snapshot.Indexing = &api.LocalEmbeddingsIndexing{
					Done: h.Embedded + h.Skipped, Total: h.Embedded + h.Skipped + h.Backlog,
					ETASeconds: h.ETASeconds, Failed: h.LastError != "", Cause: h.FailureCause,
				}
			}
		}
		if !administrator {
			httpd.RedactLocalEmbeddingsStatus(&snapshot)
		}
		if !providerVisible {
			redactLocalEmbeddingsProvider(&snapshot)
		}
		return &api.LocalEmbeddingsResponse{Body: snapshot}, nil
	}
	huma.Register(humaAPI, huma.Operation{OperationID: "getLocalEmbeddings", Method: http.MethodGet, Path: "/api/v1/embeddings/local", Errors: []int{404}}, func(ctx context.Context, _ *struct{}) (*api.LocalEmbeddingsResponse, error) { return status(ctx) })
	huma.Register(humaAPI, huma.Operation{OperationID: "turnOnLocalEmbeddings", Method: http.MethodPost, Path: "/api/v1/embeddings/local", DefaultStatus: http.StatusAccepted, Errors: []int{403, 404, 409}}, func(ctx context.Context, _ *struct{}) (*api.LocalEmbeddingsResponse, error) {
		if cfg.LocalEmbeddings == nil {
			return nil, api.NewError(404, "not_found", "local embeddings setup is unavailable", "", nil)
		}
		// Authority is checked apart from setup state, so a busy job reads as a conflict.
		if !httpd.LocalEmbeddingsAdministrator(ctx, cfg.InsecureReadonly, cfg.WebSessions) {
			return nil, api.NewError(403, "forbidden", "local embeddings setup requires daemon administration", "", nil)
		}
		if err := cfg.LocalEmbeddings.TurnOn(ctx); err != nil {
			if errors.Is(err, ErrLocalEmbeddingsBusy) || errors.Is(err, ErrLocalEmbeddingsConfigured) {
				return nil, api.NewError(409, "conflict", err.Error(), "", nil)
			}
			return nil, httpd.InternalAPIError(err)
		}
		return status(ctx)
	})
	huma.Register(humaAPI, huma.Operation{OperationID: "turnOffLocalEmbeddings", Method: http.MethodDelete, Path: "/api/v1/embeddings/local", DefaultStatus: http.StatusAccepted, Errors: []int{403, 404, 409}}, func(ctx context.Context, _ *struct{}) (*api.LocalEmbeddingsResponse, error) {
		if cfg.LocalEmbeddings == nil {
			return nil, api.NewError(404, "not_found", "local embeddings setup is unavailable", "", nil)
		}
		if !httpd.LocalEmbeddingsAdministrator(ctx, cfg.InsecureReadonly, cfg.WebSessions) {
			return nil, api.NewError(403, "forbidden", "local embeddings setup requires daemon administration", "", nil)
		}
		if err := cfg.LocalEmbeddings.TurnOff(ctx); err != nil {
			if errors.Is(err, ErrLocalEmbeddingsBusy) || errors.Is(err, ErrLocalEmbeddingsOff) {
				return nil, api.NewError(409, "conflict", err.Error(), "", nil)
			}
			return nil, httpd.InternalAPIError(err)
		}
		return status(ctx)
	})
	huma.Register(humaAPI, huma.Operation{OperationID: "restartLocalEmbeddings", Method: http.MethodPost, Path: "/api/v1/embeddings/local/restart", DefaultStatus: http.StatusAccepted, Errors: []int{403, 404, 409}}, func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		if cfg.LocalEmbeddings == nil {
			return nil, api.NewError(404, "not_found", "local embeddings setup is unavailable", "", nil)
		}
		if !httpd.LocalEmbeddingsAdministrator(ctx, cfg.InsecureReadonly, cfg.WebSessions) {
			return nil, api.NewError(403, "forbidden", "local embeddings setup requires daemon administration", "", nil)
		}
		if err := cfg.LocalEmbeddings.Restart(ctx); err != nil {
			if errors.Is(err, ErrLocalEmbeddingsBusy) {
				return nil, api.NewError(409, "conflict", err.Error(), "", nil)
			}
			return nil, httpd.InternalAPIError(err)
		}
		return &struct{}{}, nil
	})
}
