package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

// claimTransport owns one deadline and project admission through push, hub
// confirmation and local catch-up. Pull and relay turns take their own admission.
type claimTransport struct {
	started time.Time
	budget  time.Duration
	cancel  context.CancelFunc
	finish  func()
}

// Establish the deadline before admission. Even a failed admission needs
// the live budget context to distinguish a timeout from caller cancellation.
func newClaimTransport(ctx context.Context) (context.Context, *claimTransport) {
	t := &claimTransport{started: time.Now(), budget: forwardClaimBudget(ctx)}
	ctx, t.cancel = context.WithTimeout(ctx, t.budget)
	return ctx, t
}

func (t *claimTransport) acquire(ctx context.Context, cfg ServerConfig, projectID int64) error {
	finish, err := beginClaimFederationTransport(ctx, cfg, projectID)
	if err != nil {
		return err
	}
	t.finish = finish
	return nil
}

func (t *claimTransport) close() {
	if t.finish != nil {
		t.finish()
	}
	t.cancel()
}

// A timed claim only needs its target issue to reach the hub. Preserve the
// sync error separately: a later upload can fail after the target arrived.
func (t *claimTransport) syncTurn(ctx context.Context, cfg ServerConfig, b db.FederationBinding, cred config.FederationCredential, pull bool) (current db.FederationBinding, syncErr, routeErr error) {
	hook := cfg.FederationPushPending
	if pull {
		hook = cfg.FederationPullOnce
	}
	if b.RelayConfig != nil {
		hook = cfg.FederationSyncOnce
	}
	if pull || b.RelayConfig != nil {
		t.finish()
		t.finish = nil
	}
	syncErr = hook(ctx, b, cred)
	if ctx.Err() != nil {
		return current, syncErr, ctx.Err()
	}
	if t.finish == nil {
		if syncErr != nil {
			return current, syncErr, nil
		}
		if routeErr = t.acquire(ctx, cfg, b.ProjectID); routeErr != nil {
			return current, nil, routeErr
		}
	}
	current, routeErr = cfg.DB.FederationBindingByProject(ctx, b.ProjectID)
	if routeErr == nil && !sameDocbankForwardRoute(b, current) {
		routeErr = errors.New("federation route changed during sync")
	}
	return current, syncErr, routeErr
}

func (t *claimTransport) pushIssue(ctx context.Context, cfg ServerConfig, b db.FederationBinding, cred config.FederationCredential, issueUID, projectName, hubHost string) error {
	if b.RelayConfig != nil || cfg.FederationPushPending == nil {
		return nil
	}
	kept, err := cfg.DB.FederationKeptIssue(ctx, b.ProjectID, issueUID)
	if err != nil {
		return internalAPIError(err)
	}
	if kept {
		return nil
	}
	target, err := db.PendingFederationMaterializingEventID(ctx, cfg.DB, b.ProjectID, b.PushCursorEventID, issueUID)
	if err != nil {
		return internalAPIError(err)
	}
	if target == 0 {
		return nil
	}
	detail := fmt.Sprintf("waiting on hub %s to ingest pending events for project %s", hubHost, projectName)
	setRequestProgress(ctx, "claimIssue", "push_pending", detail, projectName, hubHost)
	current, pushErr, routeErr := t.syncTurn(db.WithFederationPushThrough(ctx, target), cfg, b, cred, false)
	if ctx.Err() != nil {
		if busy := syncHubBusy(pushErr, b.HubURL); busy != nil {
			logSlowForwardClaim(ctx, cfg, "push_pending", detail, projectName, hubHost, t.started, t.budget, false, pushErr)
			return busy
		}
		return ctx.Err()
	}
	data := map[string]any{"leg": "push_pending", "project": projectName, "hub": hubHost, "sent": false}
	if routeErr != nil {
		return api.NewError(http.StatusServiceUnavailable, "federation_offline", fmt.Sprintf("federation route changed for project %s while pushing pending events; claim was not sent", projectName), "retry the claim after federation sync settles", data)
	}
	pending, err := pendingPushMayMaterializeIssue(ctx, cfg.DB, current, issueUID)
	if err != nil {
		return internalAPIError(err)
	}
	if !pending {
		return nil
	}
	if busy := syncHubBusy(pushErr, b.HubURL); busy != nil {
		return busy
	}
	return api.NewError(http.StatusServiceUnavailable, "federation_offline", fmt.Sprintf("failed to push pending events for project %s to hub %s; claim was not sent", projectName, hubHost), "retry once federation sync catches up", data)
}

type claimDelivery struct {
	sent bool
	err  error
}

func sendForwardedClaim[T any](ctx context.Context, send func(context.Context) (T, error)) (T, claimDelivery) {
	trace, sent := traceClaimSend(ctx)
	reply, err := send(trace)
	return reply, claimDelivery{sent: sent.Load(), err: err}
}

func (d claimDelivery) ambiguous() bool { return d.sent && isAmbiguousClaimError(d.err) }
