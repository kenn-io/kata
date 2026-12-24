package httpd

import (
	"context"
	"errors"

	"go.kenn.io/kata/internal/api"
)

// FederationRebindMetadataFetcher validates the replacement endpoint with the
// existing project enrollment token.
type FederationRebindMetadataFetcher func(
	context.Context, string, string, int64,
) (api.ProjectFederationBody, error)

// DaemonSettings reads and saves daemon configuration.
//
//nolint:revive // This service manages daemon-wide settings, not project settings.
type DaemonSettings interface {
	Status(context.Context) (api.DaemonSettings, error)
	Save(context.Context, api.DaemonSettingsInput) (api.DaemonSettings, error)
}

// LocalEmbeddings provides setup owned by the daemon process.
type LocalEmbeddings interface {
	Status(context.Context) (api.LocalEmbeddingsStatus, error)
	TurnOn(context.Context) error
	TurnOff(context.Context) error
	Restart(context.Context) error
}

// ErrLocalEmbeddingsBusy reports an already active setup job.
var ErrLocalEmbeddingsBusy = errors.New("local embeddings setup is already running")

// ErrLocalEmbeddingsOff reports a daemon with no active provider.
var ErrLocalEmbeddingsOff = errors.New("search by meaning is already off")
