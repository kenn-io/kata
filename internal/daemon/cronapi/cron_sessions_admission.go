package cronapi

import (
	"context"
	"errors"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federationcoord"
)

// admitCronSessions holds the federation admission until the local write ends.
// When requireSummaryV2 is also true, the same hub probe confirms
// cron_run_summary_v2 and binds the endpoint fence so the write commits without
// re-acquiring the sync lock.
func admitCronSessions(ctx context.Context, cfg httpd.Config, projectID int64, requireSummaryV2 bool) (context.Context, func(), error) {
	return admitCronSpokeFeature(
		ctx, cfg, projectID,
		feddb.CronRunSessionsEventFeature,
		"run sessions cannot be recorded on this spoke: its federation binding is disabled, has push turned off, or uses a relay, so Kata cannot confirm the hub supports them",
		"Record the run without sessions, or run the command against the project's owning hub.",
		requireSummaryV2,
	)
}

// admitCronWorkflowArgv holds federation admission for a workflow write that
// carries literal argv steps so a spoke never queues an argv event behind a
// hub that cannot ingest it.
func admitCronWorkflowArgv(ctx context.Context, cfg httpd.Config, projectID int64) (context.Context, func(), error) {
	return admitCronSpokeFeature(
		ctx, cfg, projectID,
		feddb.CronWorkflowArgvEventFeature,
		"argv workflows cannot be saved on this spoke: its federation binding is disabled, has push turned off, or uses a relay, so Kata cannot confirm the hub supports them",
		"Use command or prompt steps, or run the command against the project's owning hub.",
		false,
	)
}

func admitCronSpokeFeature(ctx context.Context, cfg httpd.Config, projectID int64, feature, readOnlyMsg, readOnlyHint string, requireSummaryV2 bool) (context.Context, func(), error) {
	release, err := federationcoord.TryBeginSync(ctx, federationcoord.Key(cfg.DB.InstanceUID(), projectID), cfg.DB, projectID)
	if err != nil {
		return ctx, nil, cronForwardUnavailable("federation endpoint is busy; retry shortly")
	}
	fail := func(err error) (context.Context, func(), error) { release(); return ctx, nil, err }
	binding, err := cfg.DB.FederationBindingByProject(ctx, projectID)
	if errors.Is(err, db.ErrNotFound) {
		ctx = db.WithCronSessionsBinding(ctx, nil)
		if requireSummaryV2 {
			ctx = db.WithCronSummaryBinding(ctx, nil)
		}
		return ctx, release, nil
	}
	if err == nil && binding.Role != db.FederationRoleSpoke {
		ctx = db.WithCronSessionsBinding(ctx, &binding)
		if requireSummaryV2 {
			ctx = db.WithCronSummaryBinding(ctx, &binding)
		}
		return ctx, release, nil
	}
	if err != nil {
		return fail(cronForwardUnavailable("federation binding is unavailable"))
	}
	if !binding.Enabled || !binding.PushEnabled || binding.RelayConfig != nil {
		return fail(api.NewError(409, "federated_read_only", readOnlyMsg, readOnlyHint, nil))
	}
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_, _, client, bindingOrigin, err := cronFederationTransport(probeCtx, cfg, projectID, binding)
	if err != nil {
		return fail(err)
	}
	metadata, features, err := replica.ReadFederationHubMetadata(probeCtx, client, bindingOrigin, binding.HubProjectID)
	if errors.Is(err, replica.ErrFederationReplicaHubUnavailable) {
		return fail(cronForwardUnavailable("hub metadata is unavailable"))
	}
	if err != nil {
		return fail(replica.FederationReplicaAPIError(err))
	}
	if metadata.ProjectID != binding.HubProjectID || metadata.ProjectUID != binding.HubProjectUID {
		return fail(replica.FederationReplicaAPIError(replica.NewFederationReplicaError(replica.ErrFederationReplicaBindingConflict, "hub metadata identifies a different federation project", "use federation leave and join to repair the project binding")))
	}
	if err := feddb.RequireEventFeatures(features, feature); err != nil {
		return fail(replica.FederationFeatureError(err))
	}
	if requireSummaryV2 {
		if err := feddb.RequireEventFeatures(features, feddb.CronRunSummaryV2Feature); err != nil {
			return fail(cronSummaryUnsupported())
		}
	}
	current, err := cfg.DB.FederationBindingByProject(ctx, projectID)
	if err != nil || !current.Enabled || !current.PushEnabled || current.Role != binding.Role || current.RelayConfig != nil || current.HubURL != binding.HubURL || current.HubProjectID != binding.HubProjectID || current.HubProjectUID != binding.HubProjectUID || current.AllowInsecure != binding.AllowInsecure {
		return fail(cronForwardUnavailable("federation binding changed; retry with fresh credentials"))
	}
	ctx = db.WithCronSessionsBinding(ctx, &current)
	if requireSummaryV2 {
		ctx = db.WithCronSummaryBinding(ctx, &current)
	}
	return ctx, release, nil
}
