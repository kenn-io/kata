package federation

import (
	"context"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
)

// AdoptionCallbacks connects adoption publication, sync and finalization to a host.
type AdoptionCallbacks struct {
	Publish        func(context.Context, config.CatalogDaemonConfig, []byte, bool) (api.FederationPublicationBody, error)
	Sync           func(context.Context, db.FederationBinding, config.FederationCredential, func(int64, []db.Event), func(context.Context, db.FederationBinding) error) error
	OnRelayDrained func(context.Context, db.FederationBinding) error
}

// NewAdoptionCallbacks constructs the shared adoption callbacks for a host.
func NewAdoptionCallbacks(store db.Storage, credentials config.FederationCredentialStore) AdoptionCallbacks {
	return AdoptionCallbacks{
		Publish: func(ctx context.Context, c config.CatalogDaemonConfig, raw []byte, preview bool) (api.FederationPublicationBody, error) {
			h, err := NewHubClient(ctx, c)
			if err != nil {
				return api.FederationPublicationBody{}, err
			}
			return h.PublishFederationProject(ctx, raw, preview)
		},
		Sync: func(ctx context.Context, b db.FederationBinding, c config.FederationCredential, pulled func(int64, []db.Event), drained func(context.Context, db.FederationBinding) error) error {
			return SyncFederationOnceWithCallbacks(ctx, store, b, c, client.Opts{}, pulled, drained)
		},
		OnRelayDrained: func(ctx context.Context, b db.FederationBinding) error {
			return daemon.FinalizeFederationAdoptionAfterSync(ctx, daemon.ServerConfig{DB: store, FederationCredentials: credentials}, b)
		},
	}
}
