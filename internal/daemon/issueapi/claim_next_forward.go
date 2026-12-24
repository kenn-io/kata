package issueapi

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http/httptrace"
	"reflect"
	"sync/atomic"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/pkg/client/generated"
)

func nextUnsupported() error {
	return api.NewError(409, "federated_claim_next_unsupported", "this spoke cannot claim the next issue through its hub", "Upgrade the hub to a version that supports claiming the next ready issue from a spoke, connect this spoke directly to the project's root hub, and use a credential with access to the whole project.", nil)
}

func nextOffline() error {
	return api.NewError(503, "federation_offline", "could not sync with the hub; no claim was sent", "Check kata federation status, then try again.", map[string]any{"sent": false})
}

func nextSyncError(err error) error {
	if status, ok := errors.AsType[*claimapi.ClaimHubStatusError](err); ok {
		return httpd.FederationBridgeHubRejection(status.StatusCode)
	}
	if errors.Is(err, db.ErrFederationPushQuarantined) {
		return api.NewError(409, "federation_push_quarantined", "a quarantined push blocked the claim", "Resolve the quarantine before trying again.", nil)
	}
	return nextOffline()
}

func nextPending(key string) error {
	hint := "Run the command again with the same options and the same --idempotency-key to get the same issue."
	if key == "" {
		hint = "Check which issues you own before claiming again, because running it again can claim a second issue."
	}
	return api.NewError(504, api.CodeClaimPending, "the hub may have assigned you an issue, but this spoke could not confirm it", hint, map[string]any{"sent": true, "pending": true})
}

func forwardNextClaim(ctx context.Context, cfg httpd.Config, project db.Project, in *api.ClaimNextReadyIssueRequest) (*api.ClaimNextReadyIssueResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, httpd.ForwardClaimBudget(ctx))
	defer cancel()
	through, err := cfg.DB.MaxEventID(ctx)
	if err != nil {
		return nil, nextOffline()
	}
	finish, err := claimapi.BeginClaimFederationTransport(ctx, cfg, project.ID)
	if err != nil {
		return nil, nextOffline()
	}
	defer finish()
	b, err := cfg.DB.FederationBindingByProject(ctx, project.ID)
	if err != nil || !b.Enabled || !b.PushEnabled || b.Role != db.FederationRoleSpoke || b.HubProjectUID != project.UID {
		return nil, nextOffline()
	}
	push, pull := cfg.FederationPushPending, cfg.FederationPullOnce
	if relay := b.RelayConfig; relay != nil {
		if len(relay.HubPath) != 2 || relay.UpstreamRevoked || relay.Validate(cfg.DB.InstanceUID()) != nil {
			return nil, nextUnsupported()
		}
		push, pull = cfg.FederationSyncOnce, cfg.FederationSyncOnce
	}
	if push == nil || pull == nil {
		return nil, nextOffline()
	}
	remote, cred, err := claimapi.ClaimForwardClientWithTimeout(ctx, cfg, b, 0)
	if err != nil {
		return nil, nextOffline()
	}
	client, err := remote.ForwardClient()
	if err != nil {
		return nil, nextOffline()
	}
	meta, err := client.GetFederationProjectMetadataWithResponse(ctx, &generated.GetFederationProjectMetadataRequestOptions{PathParams: &generated.GetFederationProjectMetadataPath{ProjectID: b.HubProjectID}})
	if err != nil || meta == nil || meta.JSON200 == nil {
		return nil, nextSyncError(err)
	}
	if meta.JSON200.ClaimNextReady == nil || !*meta.JSON200.ClaimNextReady {
		return nil, nextUnsupported()
	}
	if meta.JSON200.ProjectUID != project.UID {
		return nil, nextOffline()
	}
	ctx = db.WithFederationPushThrough(ctx, through)
	if err := push(ctx, b, cred); err != nil {
		return nil, nextSyncError(err)
	}
	req := &generated.ClaimNextReadyIssueRequestOptions{
		PathParams: &generated.ClaimNextReadyIssuePath{ProjectID: b.HubProjectID},
		Body: &generated.ClaimNextReadyIssueBody{
			Actor: &cred.Actor, TTLSeconds: in.Body.TTLSeconds,
			Labels: in.Body.Labels, ExcludeLabels: in.Body.ExcludeLabels,
		},
	}
	if in.IdempotencyKey != "" {
		req.Header = &generated.ClaimNextReadyIssueHeaders{IdempotencyKey: &in.IdempotencyKey}
	}
	var sent atomic.Bool
	traceCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaders: func() { sent.Store(true) }})
	resp, err := client.ClaimNextReadyIssueWithResponse(traceCtx, req)
	if err != nil {
		if !claimapi.IsAmbiguousClaimError(err) {
			return nil, assignmentClaimForwardError(err)
		}
		if !sent.Load() {
			return nil, nextOffline()
		}
		return nil, nextPending(in.IdempotencyKey)
	}
	var reply api.ClaimNextReadyIssueResponseBody
	if resp == nil || json.Unmarshal(resp.Body, &reply) != nil {
		return nil, nextPending(in.IdempotencyKey)
	}
	if reply.Issue == nil {
		return &api.ClaimNextReadyIssueResponse{}, nil
	}
	for {
		if err := pull(ctx, b, cred); err != nil {
			return nil, nextPending(in.IdempotencyKey)
		}
		local, err := cfg.DB.IssueByUID(ctx, reply.Issue.UID, db.IncludeDeletedNo)
		expiry, expected := local.AssignmentExpiresOn, reply.Issue.AssignmentExpiresOn
		sameExpiry := expiry == expected || (expiry != nil && expected != nil && expiry.Equal(*expected))
		if err == nil && local.ProjectID == project.ID && reflect.DeepEqual(local.Owner, reply.Issue.Owner) && sameExpiry {
			held := reply.Held && nextClaimHeld(local, cred.Actor, time.Now())
			out, err := nextClaimResponse(ctx, cfg, db.ClaimResult{Issue: local, Changed: reply.Changed}, held)
			if err != nil {
				return nil, nextPending(in.IdempotencyKey)
			}
			return out, nil
		}
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return nil, nextPending(in.IdempotencyKey)
		}
		current, err := cfg.DB.FederationBindingByProject(ctx, project.ID)
		if err != nil || current.PullCursorEventID <= b.PullCursorEventID {
			return nil, nextPending(in.IdempotencyKey)
		}
		b = current
	}
}
