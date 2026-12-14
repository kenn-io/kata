package daemon

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/roamsync"
)

func roamDestination(cfg ServerConfig) (roamsync.Config, error) {
	pin, err := config.NormalizeRoamResearchSyncConfig(cfg.RoamResearchSyncConfig)
	if err != nil || pin.Graph == "" {
		return roamsync.Config{}, api.NewError(http.StatusBadRequest, "roam_research_not_configured", "Roam Research sync requires a configured graph on the daemon", "Configure [roam_research_sync] and restart the standalone daemon. Embedded hosts do not support Roam sync.", nil)
	}
	return roamsync.Destination(pin), nil
}

func roamDestinationMismatch() error {
	return api.NewError(http.StatusBadRequest, "roam_research_destination_mismatch", "Roam destination must match the daemon's configured graph, transport and endpoint", "", nil)
}

func roamResearchSyncEnableParams(ctx context.Context, cfg ServerConfig, in *api.EnableIssueSyncRequest) (db.UpsertIssueSyncBindingParams, error) {
	var empty db.UpsertIssueSyncBindingParams
	if err := issueSyncEnableAuthority(ctx, cfg.DB, in.ProjectID, roamsync.Provider); err != nil {
		return empty, err
	}
	target, err := roamDestination(cfg)
	if err != nil {
		return empty, err
	}
	if mode := in.Body.StatusSync; mode != nil && *mode != "outbound" {
		return empty, api.NewError(http.StatusBadRequest, "validation", "Roam Research supports only outbound status sync", "", nil)
	}
	allowed := map[string]string{"graph": target.Graph, "transport": target.Transport, "endpoint": target.Endpoint}
	for key, value := range in.Body.Config {
		if key == "endpoint" {
			endpoint, ok := value.(string)
			if !ok || strings.TrimSpace(endpoint) == "" {
				return empty, roamDestinationMismatch()
			}
			requested := cfg.RoamResearchSyncConfig
			requested.Endpoint = endpoint
			normalized, err := config.NormalizeRoamResearchSyncConfig(requested)
			if err != nil {
				return empty, roamDestinationMismatch()
			}
			value = normalized.Endpoint
		}
		if expected, ok := allowed[key]; !ok || value != expected {
			return empty, roamDestinationMismatch()
		}
	}
	interval := 60
	expected := &db.IssueSyncBindingPrecondition{}
	existing, err := cfg.DB.IssueSyncBindingByProject(ctx, in.ProjectID)
	if err == nil {
		if existing.Provider != roamsync.Provider || existing.SourceKey != target.SourceKey() || existing.RemoteID != target.Graph {
			return empty, issueSyncStorageError(db.ErrIssueSyncProjectAlreadyBound, roamsync.Provider)
		}
		stored, decodeErr := roamsync.DecodeConfig(existing.Config)
		if decodeErr != nil || stored.Graph != target.Graph {
			return empty, api.NewError(http.StatusBadRequest, "validation", "cannot replace an unrecognized Roam binding configuration", "Check the daemon version and the stored graph.", nil)
		}
		interval = existing.IntervalSeconds
		expected = &db.IssueSyncBindingPrecondition{ID: existing.ID, Config: existing.Config, IntervalSeconds: interval}
	} else if !errors.Is(err, db.ErrNotFound) {
		return empty, issueSyncStorageError(err, roamsync.Provider)
	}
	interval, err = issueSyncIntervalSeconds(in.Body, interval, "Roam Research")
	if err != nil {
		return empty, err
	}
	raw, err := target.Encode()
	if err != nil {
		return empty, internalAPIError(err)
	}
	return db.UpsertIssueSyncBindingParams{ProjectID: in.ProjectID, Provider: roamsync.Provider, SourceKey: target.SourceKey(), RemoteID: target.Graph, DisplayName: target.Graph, Config: raw, IntervalSeconds: interval, ExpectedBinding: expected}, nil
}

func roamResearchSyncRunner(cfg ServerConfig) *issuesync.Runner {
	return issuesync.NewRunner(issuesync.RunnerConfig{Store: cfg.DB, Adapter: roamsync.NewAdapter(cfg.RoamResearchSyncConfig), Progress: cfg.RoamResearchSyncProgress, Logger: cfg.Logger})
}
