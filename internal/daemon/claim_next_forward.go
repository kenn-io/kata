package daemon

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/httpurl"
	"golang.org/x/mod/semver"
)

// The signature covers the body but not the Idempotency-Key header.
func nextSigningDigest(projectUID, key string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte("claimNextReadyIssue\x00"+projectUID+"\x00"+key)))
}

func nextOffline(message string) error {
	return api.NewError(503, "federation_offline", message, "Check the connection and retry with the same key.", map[string]any{"sent": false})
}

func nextPending() error {
	return api.NewError(504, api.CodeClaimPending, "the hub may have assigned an issue but the result could not be confirmed locally", "Retry only with the same --idempotency-key on this spoke.", map[string]any{"sent": true, "pending": true})
}

func nextCredential(ctx context.Context, cfg ServerConfig, p db.Project, b db.FederationBinding) (config.FederationCredential, error) {
	c, found, err := cfg.federationCredentialStore().FederationCredential(ctx, p.UID)
	if err != nil || !found || c.LeavePending || c.NativeLeave != nil {
		return c, nextOffline("claim credentials are unavailable")
	}
	// Transport normalization overwrites both target fields. Check the stored
	// credential first, including after any turn outside our admission.
	origin, e1 := httpurl.CanonicalHTTPBaseURL(c.HubURL)
	target, e2 := httpurl.CanonicalHTTPBaseURL(b.HubURL)
	if e1 != nil || e2 != nil || origin != target || c.HubProjectID != b.HubProjectID || b.HubProjectUID != p.UID || b.ProjectID != p.ID {
		return c, nextOffline("credential and federation binding disagree")
	}
	return c, nil
}

func forwardNextClaim(ctx context.Context, cfg ServerConfig, p db.Project, b db.FederationBinding, principal db.ClaimPrincipal, in *api.ClaimNextReadyIssueRequest, finish func()) (*api.ClaimNextReadyIssueResponse, error) {
	defer func() {
		if finish != nil {
			finish()
		}
	}()
	if !b.PushEnabled {
		return nil, federationReadOnlyError(db.ErrFederatedReadOnly)
	}
	relay := b.RelayConfig
	if issueScopeFromContext(ctx) != nil || (relay != nil && (relay.Validate(cfg.DB.InstanceUID()) != nil || len(relay.HubPath) != 2 || relay.UpstreamRevoked)) {
		return nil, db.ErrFederatedSpokeUnsupported
	}
	if err := validateForwardedNext(in); err != nil {
		return nil, err
	}
	push, pull := cfg.FederationPushPending, cfg.FederationPullOnce
	if relay != nil {
		push, pull = cfg.FederationSyncOnce, cfg.FederationSyncOnce
	}
	if push == nil || pull == nil {
		return nil, nextOffline("federation synchronization is unavailable")
	}
	stored, err := nextCredential(ctx, cfg, p, b)
	if err != nil {
		return nil, err
	}
	progress := func(leg string) {
		setRequestProgress(ctx, "claimNextReadyIssue", leg, "forwarding claim-next", p.Name, hubHostLabel(b.HubURL))
	}
	progress("hub_client")
	client, cred, err := newClaimForwardClientWithTimeout(ctx, b, stored, 0)
	if err != nil {
		return nil, nextOffline("cannot connect to the claim hub")
	}
	for _, grant := range []string{"claim", "pull", "push"} {
		if !federationCapabilitiesContain(cred.Capabilities, grant) {
			return nil, api.NewError(403, "auth_invalid", "claim-next requires claim, pull and push capabilities", "", nil)
		}
	}
	if err := verifyNextHub(ctx, client, b); err != nil {
		return nil, err
	}
	// Direct push expects caller-held admission. Pull and relay sync acquire
	// their own and drain bounded turns. Never nest same-project admissions.
	syncTurn := func(ctx context.Context, before bool) error {
		hook := pull
		if before {
			hook = push
		}
		if !before || relay != nil {
			finish()
			finish = nil
		}
		if err := hook(ctx, b, cred); err != nil {
			if busy := syncHubBusy(err, b.HubURL); busy != nil {
				return busy
			}
			return nextOffline("pending federation changes could not be synchronized")
		}
		if finish == nil {
			var err error
			finish, err = beginClaimFederationTransport(ctx, cfg, p.ID)
			if err != nil {
				return nextOffline("cannot resume federation transport")
			}
		}
		current, err := cfg.DB.FederationBindingByProject(ctx, p.ID)
		if err != nil || !sameDocbankForwardRoute(b, current) || current.Actor != b.Actor || !reflect.DeepEqual(current.RelayConfig, relay) {
			return nextOffline("federation route changed during sync")
		}
		fresh, err := nextCredential(ctx, cfg, p, current)
		if err != nil || !reflect.DeepEqual(fresh, stored) {
			return nextOffline("federation credential changed during sync")
		}
		b = current
		return nil
	}
	progress("push_pending")
	if err := syncTurn(ctx, true); err != nil {
		return nil, err
	}
	if err := checkNextPush(ctx, cfg.DB, b); err != nil {
		return nil, err
	}
	if err := cronForwardAdmission(ctx, cfg.DB, p.ID, p.UID); err != nil {
		if apiErr, ok := errors.AsType[*api.APIError](err); ok {
			return nil, apiErr
		}
		return nil, nextOffline("cannot revalidate the project")
	}
	progress("hub_claim")
	body := in.Body
	body.Actor = cred.Actor
	identity := nextForwardedCaller(ctx, b, principal, cfg.DB.InstanceUID())
	body.ForwardedClientKind = identity.ClientKind
	body.ForwardedActorDigest = identity.ActorDigest
	body.IdempotencyKeyDigest = nextSigningDigest(p.UID, in.IdempotencyKey)
	trace, sent := traceClaimSend(ctx)
	reply, err := client.ClaimNextReadyIssue(trace, b.HubProjectID, body, in.IdempotencyKey)
	if err != nil {
		return nil, nextHubError(err, sent.Load())
	}
	a := reply.Assignment
	if a == nil {
		return &api.ClaimNextReadyIssueResponse{Body: api.ClaimNextReadyIssueResponseBody{Events: []db.Event{}}}, nil
	}
	if a.ProjectUID != p.UID || a.IssueUID == "" || a.EventUID == "" || (reply.Held && (a.Owner == nil || a.AssignmentExpiresOn == nil)) {
		return nil, nextPending()
	}
	positions := []string{a.EventUID}
	if a.OriginalEventUID != "" {
		// A post-reset renewal alone cannot confirm the original assignment.
		positions = append(positions, a.OriginalEventUID)
	}
	progress("apply_local")
	var requestedHistory bool
	for {
		cursor := b.PullCursorEventID
		pullCtx := ctx
		if requestedHistory {
			pullCtx = db.WithNextClaimPull(ctx, a.IssueUID, cmp.Or(a.OriginalEventUID, a.EventUID))
		}
		if err := syncTurn(pullCtx, false); err != nil {
			return nil, nextPending()
		}
		events, err := cfg.DB.EventsByUIDs(ctx, p.ID, positions)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return nil, nextPending()
		}
		if len(events) == len(positions) {
			for _, ev := range events {
				if db.EventIssueUID(ev.IssueUID) != a.IssueUID || !enrollmentAssignmentEventTypes[ev.Type] {
					return nil, nextPending()
				}
			}
			return materializeNextResponse(ctx, cfg, p, reply, cred.Actor)
		}
		if relay != nil || requestedHistory {
			return nil, nextPending()
		}
		if b.PullCursorEventID <= cursor {
			if b.ReplayHorizonEventID <= 1 {
				return nil, nextPending()
			}
			// The direct feed is caught up. A reset snapshot can omit the
			// assignment, so ask once for the issue's pre-snapshot history.
			requestedHistory = true
		}
	}
}

func nextForwardedCaller(ctx context.Context, b db.FederationBinding, principal db.ClaimPrincipal, instanceUID string) forwardedNextCaller {
	identity := forwardedNextCaller{ClientKind: boundSpokeClaimPrincipal(b, principal, instanceUID).ClientKind}
	// Direct identity tokens and trusted proxies share the CLI lease kind.
	// Bind their authenticated actor separately, without forwarding a name
	// or trusting any caller-supplied digest. Host and relay kinds already
	// carry the bound holder identity.
	if caller, ok := PrincipalFromContext(ctx); ok && b.RelayConfig == nil && (caller.Kind == PrincipalDBToken || caller.Kind == PrincipalTrustedProxy) {
		identity.ActorDigest = fmt.Sprintf("%x", sha256.Sum256([]byte("kata:next-claim-actor:v1\x00"+principal.Holder)))
	}
	return identity
}

func materializeNextResponse(ctx context.Context, cfg ServerConfig, p db.Project, reply api.ClaimNextReadyIssueResponseBody, actor string) (*api.ClaimNextReadyIssueResponse, error) {
	a := reply.Assignment
	snapshot, err := cfg.DB.NextClaimAssignment(ctx, p.UID, a.IssueUID, cmp.Or(a.OriginalEventUID, a.EventUID))
	if err != nil {
		return nil, nextPending()
	}
	local := snapshot.Issue
	if local.ProjectID != p.ID || local.ProjectUID != p.UID || authorizeIssueScopedIssue(ctx, cfg.DB, local) != nil {
		return nil, nextPending()
	}
	if !reflect.DeepEqual(local.Owner, a.Owner) || !db.SameOptionalTimestamp(local.AssignmentExpiresOn, a.AssignmentExpiresOn) {
		return nil, nextPending()
	}
	// The spoke can observe a later expiry or closure, but cannot extend
	// a lease that the hub already considers over.
	held := reply.Held && snapshot.AssignmentCurrent && nextClaimHeld(local, actor, time.Now())
	out, err := localNextResponse(ctx, cfg, db.ClaimResult{Issue: local, Changed: reply.Changed}, held)
	if err != nil {
		return nil, nextPending()
	}
	return out, nil
}

func checkNextPush(ctx context.Context, store db.Storage, b db.FederationBinding) error {
	quarantines, err := store.ActiveFederationQuarantinesByProject(ctx, b.ProjectID)
	if err != nil || len(quarantines) > 0 {
		return nextOffline("federation sync is quarantined")
	}
	if b.RelayConfig != nil {
		pending, err := store.PendingRelayDeliveries(ctx, b.RelayConfig.BindingUID, db.RelayStreamEvent, 1)
		if err != nil || len(pending) > 0 {
			return nextOffline("relay push incomplete")
		}
	} else {
		pending, err := store.PendingFederationPushEvents(ctx, b.ProjectID, store.InstanceUID(), b.PushCursorEventID, 1)
		if err != nil || len(pending) > 0 {
			return nextOffline("federation push incomplete")
		}
	}
	return nil
}

func nextHubError(err error, sent bool) error {
	if sent && isAmbiguousClaimError(err) {
		return nextPending()
	}
	if isTransportClaimError(err) {
		return nextOffline("cannot reach the claim hub")
	}
	err = assignmentClaimForwardError(err)
	if apiErr, ok := errors.AsType[*api.APIError](err); ok && apiErr.Code == claimNextUnsupportedCode {
		// Rebuild the hint with the spoke's local project name.
		return db.ErrFederatedSpokeUnsupported
	}
	return err
}

func verifyNextHub(ctx context.Context, client *claimHubClient, b db.FederationBinding) error {
	relay := b.RelayConfig
	var meta api.ProjectFederationBody
	endpoint := fmt.Sprintf("%s/api/v1/projects/%d/federation/metadata", client.baseURL, b.HubProjectID)
	if err := client.assignmentRequest(ctx, endpoint, nil, "", "", &meta); err != nil {
		return nextHubError(err, false)
	}
	if !meta.ClaimNextReady || semver.Compare("v"+meta.APISchemaVersion, "v"+api.NextClaimForwardAPIVersion) < 0 {
		return db.ErrFederatedSpokeUnsupported
	}
	if meta.ProjectID != b.HubProjectID || meta.ProjectUID != b.HubProjectUID || (relay == nil) != (meta.Relay == nil) {
		return nextOffline("unexpected hub project or relay route")
	}
	if relay != nil && (meta.Relay == nil || meta.Relay.BindingUID != relay.BindingUID || meta.Relay.UpstreamInstanceUID != relay.AuthorityUID) {
		return nextOffline("unexpected hub project or relay route")
	}

	return nil
}
