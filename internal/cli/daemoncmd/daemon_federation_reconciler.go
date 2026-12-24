package daemoncmd

import (
	"context"
	"log"
	"uuid"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
)

type federationConfigReconciler interface {
	Run(context.Context) error
	Health() federation.Health
	ProjectStatus(string) (federation.ProjectReconciliationStatus, bool)
	NotifyProviderRefused(string, uuid.UUID)
}

var newFederationConfigReconciler = func(
	cfg federation.ReconcilerConfig,
) federationConfigReconciler {
	return federation.NewReconciler(cfg)
}

// StartFederationConfigReconciler starts the worker that applies the
// federation settings, and returns its health.
func StartFederationConfigReconciler(
	ctx context.Context,
	workers *DaemonWorkerGroup,
	drainAdmission activity.WaitableAdmission,
	daemonConfig *config.DaemonConfig,
	store db.Storage,
	federationWake func(),
	projectEventSink func(db.Event, activity.Admission),
	projectResetSink func(projectID, cursor int64),
	daemonLog *log.Logger,
) (func() api.FederationConfigHealth, func(string) (api.FederationConfigReconciliationStatus, bool), func(string, uuid.UUID)) {
	if len(daemonConfig.Federation.Projects) == 0 {
		// Removed provider mappings still have exact cleanup work. A plain
		// daemon with no provider state needs no reconciliation worker.
		credentials, err := config.ReadFederationCredentials()
		if err != nil {
			return func() api.FederationConfigHealth {
				return api.FederationConfigHealth{Pending: 1, LastErrorCategory: "credential_io"}
			}, nil, nil
		}
		pendingProvider := false
		for _, credential := range credentials.Projects {
			pendingProvider = pendingProvider || credential.Provider != nil
		}
		if !pendingProvider {
			return nil, nil, nil
		}
	}

	targets := make([]federation.Target, 0, len(daemonConfig.Federation.Projects))
	for _, mapping := range daemonConfig.Federation.Projects {
		catalog, _ := daemonConfig.CatalogDaemon(mapping.Hub)
		targets = append(targets, federation.Target{
			Catalog: catalog,
			Mapping: mapping,
		})
	}
	reconciler := newFederationConfigReconciler(federation.ReconcilerConfig{
		Store:       store,
		Credentials: config.DefaultFederationCredentialStore(),
		Targets:     targets,
		HubFactory: func(
			ctx context.Context, catalog config.CatalogDaemonConfig,
		) (federation.Hub, error) {
			return federation.NewHubClient(ctx, catalog)
		},
		Wake:                 federationWake,
		ProjectEventSinkFrom: projectEventSink,
		ProjectResetSink:     projectResetSink,
		DrainAdmission:       drainAdmission,
		Logger:               daemonLog,
	})
	workers.Go(func() {
		_ = reconciler.Run(ctx)
	})
	health := func() api.FederationConfigHealth {
		h := reconciler.Health()
		return api.FederationConfigHealth{
			Configured:        h.Configured,
			Reconciled:        h.Reconciled,
			Pending:           h.Pending,
			Conflicted:        h.Conflicted,
			LastAttemptAt:     h.LastAttemptAt,
			LastSuccessAt:     h.LastSuccessAt,
			LastErrorCategory: h.LastErrorCategory,
			LastErrorStatus:   h.LastErrorStatus,
		}
	}
	projectStatus := func(projectName string) (api.FederationConfigReconciliationStatus, bool) {
		status, ok := reconciler.ProjectStatus(projectName)
		if !ok || status.State == "reconciled" {
			return api.FederationConfigReconciliationStatus{}, false
		}
		return api.FederationConfigReconciliationStatus{
			State:             status.State,
			LastAttemptAt:     status.LastAttemptAt,
			NextAttemptAt:     status.NextAttemptAt,
			LastErrorCategory: status.LastErrorCategory,
			LastErrorStatus:   status.LastErrorStatus,
		}, true
	}
	return health, projectStatus, reconciler.NotifyProviderRefused
}
