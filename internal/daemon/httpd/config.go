package httpd

import (
	"context"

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
