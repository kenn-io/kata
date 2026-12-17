package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shellquote"
)

func claimNextReadyIssueHandler(cfg ServerConfig) func(context.Context, *api.ClaimNextReadyIssueRequest) (*api.ClaimNextReadyIssueResponse, error) {
	return func(ctx context.Context, in *api.ClaimNextReadyIssueRequest) (*api.ClaimNextReadyIssueResponse, error) {
		operation := federationTransportOperation("claimNextReadyIssue")
		if in.Authorization != "" && !hasBearerHeader(in.Authorization) {
			return nil, api.NewError(403, "auth_invalid", "invalid authorization header", "", nil)
		}
		ctx, principal, err := resolveClaimPrincipalWithFallback(ctx, cfg, in.ProjectID, in.Authorization,
			api.ClaimActionBody{Holder: in.Body.Actor, ClientKind: "cli"}, operation, true, false)
		if err != nil {
			return nil, err
		}
		var caller *forwardedNextCaller
		if principal.Enrollment {
			// Signing capabilities are alternatives. Each required direction
			// needs its own host decision and in-transaction enrollment fence.
			requireGrant := func(ctx context.Context, capability string) (context.Context, error) {
				ctx, grant, err := authorizeFederationRequest(ctx, cfg, in.Authorization, in.ProjectID, capability, operation)
				if err != nil {
					return ctx, err
				}
				if principal.Federation == nil || grant.EnrollmentID != principal.Federation.EnrollmentID || grant.SpokeInstanceUID != principal.HolderInstanceUID || grant.Actor != principal.Holder {
					return ctx, federationCredentialDenied()
				}
				return ctx, nil
			}
			ctx, err = requireGrant(ctx, "pull")
			if err != nil {
				return nil, err
			}
			ctx, err = requireGrant(ctx, "push")
			if err != nil {
				return nil, err
			}
			if err := validateForwardedNext(in); err != nil {
				return nil, err
			}
			// Only the enrolled spoke supplies a bound lease identity. Older
			// direct spokes omit it and keep the CLI default.
			if kind := strings.TrimSpace(in.Body.ForwardedClientKind); kind != "" {
				principal.ClientKind = kind
			}
			principal.RequireExactClientKind = true
			caller = &forwardedNextCaller{ClientKind: principal.ClientKind, ActorDigest: in.Body.ForwardedActorDigest}
		}
		ctx, err = authorizeHostProjectScope(ctx, []int64{in.ProjectID}, nil, false)
		if err != nil {
			return nil, err
		}
		project, err := activeProjectByID(ctx, cfg.DB, in.ProjectID)
		if err != nil {
			return nil, err
		}
		actor := strings.TrimSpace(principal.Holder)
		if principal.AuthenticatedHost {
			actor, err = attributedActor(ctx, in.Body.Actor)
			if err != nil {
				return nil, err
			}
		}
		if err := validateActor(actor); err != nil {
			return nil, err
		}
		invalidLabel := func(label string) bool { return !db.ValidLabel(strings.ToLower(label)) }
		if slices.ContainsFunc(in.Body.Labels, invalidLabel) || slices.ContainsFunc(in.Body.ExcludeLabels, invalidLabel) {
			return nil, api.NewError(400, "validation", invalidLabelMessage, "", nil)
		}
		params := db.ClaimNextReadyParams{
			Actor: actor, Principal: principal.ClaimPrincipal,
			TTL: time.Duration(in.Body.TTLSeconds) * time.Second,
			Filter: db.ReadyIssuesFilter{Labels: in.Body.Labels, ExcludeLabels: in.Body.ExcludeLabels,
				DefaultTimezone: cfg.defaultTimezone(), IssueScope: issueScopeFromContext(ctx)},
		}

		binding, err := cfg.DB.FederationBindingByProject(ctx, project.ID)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return nil, internalAPIError(err)
		}
		if principal.Enrollment || (binding.Enabled && binding.Role == db.FederationRoleSpoke) {
			var transport *claimTransport
			ctx, transport = newClaimTransport(ctx)
			defer transport.close()
			if err := transport.acquire(ctx, cfg, project.ID); err != nil {
				return nil, nextOffline("cannot coordinate claim with federation sync")
			}
			if !principal.Enrollment {
				// The route may have changed while waiting for admission.
				binding, err = cfg.DB.FederationBindingByProject(ctx, project.ID)
				if err != nil || !binding.Enabled || binding.Role != db.FederationRoleSpoke {
					return nil, nextOffline("federation route changed before forwarding")
				}
				out, err := forwardNextClaim(ctx, cfg, project, binding, principal.ClaimPrincipal, in, transport)
				if errors.Is(err, db.ErrFederatedSpokeUnsupported) {
					return nil, claimNextUnsupported(project.Name, params.Filter)
				}
				return out, err
			}
			signed := ctx.Value(federationSigningAdmissionContextKey{}) != nil
			digest := in.Body.IdempotencyKeyDigest
			if (signed || digest != "") && digest != nextSigningDigest(project.UID, in.IdempotencyKey) {
				return nil, api.NewError(400, "validation", "idempotency key does not match the signed body", "", nil)
			}
			if err := requireHubClaimBinding(ctx, cfg.DB, project.ID); err != nil {
				return nil, err
			}
		} else if binding.Enabled && binding.Role != db.FederationRoleHub {
			return nil, claimNextUnsupported(project.Name, params.Filter)
		}
		result, err := claimNextReady(ctx, cfg, project, params, in.IdempotencyKey, caller)
		if err != nil {
			return nil, err
		}
		if result.Changed {
			cfg.Publish().EventsByProject(result.Events)
		}
		if result.Receipt != nil {
			actor = result.Receipt.Actor
		}
		held := result.Changed || (result.AssignmentCurrent && nextClaimHeld(result.Issue, actor, time.Now()))
		if principal.Enrollment {
			return enrollmentNextResponse(project.ID, result, held)
		}
		return localNextResponse(ctx, cfg, result, held)
	}
}

func localNextResponse(ctx context.Context, cfg ServerConfig, result db.ClaimResult, held bool) (*api.ClaimNextReadyIssueResponse, error) {
	events, _, err := scopedMutationEvents(ctx, cfg.DB, result.Events)
	if err != nil {
		return nil, claimNextResponseError(result.Issue.UID)
	}
	out := &api.ClaimNextReadyIssueResponse{}
	out.Body.Events = nonNilEvents(events)
	out.Body.Changed = result.Changed
	out.Body.Held = held
	if len(events) > 0 {
		out.Body.Event = &events[len(events)-1]
	}
	if result.Issue.ID != 0 {
		var issues []api.IssueOut
		err := cfg.DB.RetryTransient(ctx, func() error {
			var err error
			issues, err = hydrateIssueOuts(ctx, cfg.DB, cfg.defaultTimezone(), result.Issue.ProjectID, []db.Issue{result.Issue})
			return err
		})
		if err != nil || len(issues) != 1 {
			return nil, claimNextResponseError(result.Issue.UID)
		}
		addIssueWebURLs(cfg, issues)
		out.Body.Issue = &issues[0]
	}
	return out, nil
}

func claimNextResponseError(uid string) error {
	return api.NewError(500, "internal", "claim recorded but issue details could not be loaded",
		"Check the current assignment with kata show "+uid+" before requesting more work.",
		map[string]any{"issue_uid": uid})
}

func claimNextReady(ctx context.Context, cfg ServerConfig, project db.Project, p db.ClaimNextReadyParams, key string, caller *forwardedNextCaller) (db.ClaimResult, error) {
	if key != "" {
		p.IdempotencyKey = key
		fingerprint, err := claimNextFingerprint(project.UID, p, caller)
		if err != nil {
			return db.ClaimResult{}, internalAPIError(err)
		}
		p.IdempotencyFingerprint = fingerprint
	}
	// Only the receipt links a key to a hub selection. Relays omit it,
	// and a direct pull may not have reached it before detach. Without
	// that event a retry is indistinguishable from a fresh local key.
	result, err := cfg.DB.ClaimNextReady(ctx, project.ID, p)
	if errors.Is(err, db.ErrFederatedSpokeUnsupported) {
		return db.ClaimResult{}, claimNextUnsupported(project.Name, p.Filter)
	}
	if err != nil {
		if apiErr := federationReadOnlyError(err); apiErr != nil {
			return db.ClaimResult{}, apiErr
		}
		return db.ClaimResult{}, internalAPIError(err)
	}
	// After detach, a direct pull may have retained the hub receipt. Rebuild
	// the forwarded fingerprint with its enrollment actor and this caller's
	// identity and instance, even if the issue has since changed hands.
	if r := result.Receipt; r != nil && caller == nil && r.OriginInstanceUID != cfg.DB.InstanceUID() {
		binding := db.FederationBinding{Role: db.FederationRoleSpoke, Actor: r.Actor}
		identity := nextForwardedCaller(ctx, binding, p.Principal, cfg.DB.InstanceUID())
		p.Actor, p.Principal.Holder = r.Actor, r.Actor
		p.IdempotencyFingerprint, err = claimNextFingerprint(project.UID, p, &identity)
		if err != nil {
			return db.ClaimResult{}, internalAPIError(err)
		}
	}
	if err := authorizeNextClaimReplay(ctx, cfg.DB, project.ID, result, p.IdempotencyFingerprint); err != nil {
		return db.ClaimResult{}, err
	}
	return result, nil
}

func nextClaimHeld(issue db.Issue, actor string, now time.Time) bool {
	return issue.Status == "open" && issue.Owner != nil && *issue.Owner == actor &&
		issue.AssignmentExpiresOn != nil && issue.AssignmentExpiresOn.After(now)
}

const claimNextUnsupportedCode = "federated_claim_next_unsupported"

func claimNextUnsupported(project string, filter db.ReadyIssuesFilter) error {
	scope := " --project " + shellquote.Quote(project)
	var preview strings.Builder
	preview.WriteString("kata next --unowned" + scope)
	for _, label := range filter.Labels {
		preview.WriteString(" --label " + shellquote.Quote(label))
	}
	for _, label := range filter.ExcludeLabels {
		preview.WriteString(" --no-label " + shellquote.Quote(label))
	}
	return api.NewError(409, claimNextUnsupportedCode, "this federation route does not support claim-next",
		"Use a current hub and a direct or one-hop connection with project-wide authority. "+
			"To claim by reference, keep the same daemon and workspace. Run "+preview.String()+
			", then kata claim <ref> --if-unowned --ttl <duration>"+scope+". Use the same duration you requested.", nil)
}

func claimNextUnavailable() error {
	return api.NewError(409, "idempotency_unavailable", "the previously claimed issue is unavailable", "", nil)
}

func authorizeNextClaimReplay(ctx context.Context, store db.Storage, projectID int64, result db.ClaimResult, fingerprint string) error {
	if result.Receipt == nil {
		return nil
	}
	if result.Receipt.IssueUID != "" {
		current := result.Issue
		if current.ID == 0 || current.ProjectID != projectID {
			return claimNextUnavailable()
		}
		// Reauthorize the current issue before even revealing a mismatch.
		ctx, err := authorizeHostProjectScope(ctx, []int64{current.ProjectID}, nil, false)
		if err == nil {
			_, err = activeProjectByID(ctx, store, current.ProjectID)
		}
		if err == nil {
			err = authorizeIssueScopedIssue(ctx, store, current)
		}
		if err != nil {
			if apiErr, ok := errors.AsType[*api.APIError](err); ok && apiErr.Status < 500 {
				return claimNextUnavailable()
			}
			return err
		}
	}
	if result.Receipt.Fingerprint != fingerprint {
		return api.NewError(409, "idempotency_mismatch", "idempotency key already used for a different claim", "", nil)
	}
	return nil
}

// forwardedNextCaller distinguishes users sharing an enrollment. Local
// claims already bind the holder and keep their original fingerprint.
type forwardedNextCaller struct {
	ClientKind  string
	ActorDigest string
}

func claimNextFingerprint(projectUID string, p db.ClaimNextReadyParams, caller *forwardedNextCaller) (string, error) {
	normalize := func(labels []string) []string {
		normalized := lowerAll(labels)
		slices.Sort(normalized)
		return slices.Compact(normalized)
	}
	// Receipts persist absent labels as [] while pagination.Fingerprint encodes them as null.
	encoded, err := json.Marshal(struct {
		Version                                      int
		ProjectUID, Actor, Holder, HolderInstanceUID string
		TTLSeconds                                   int64
		Labels, ExcludeLabels                        []string
		Caller                                       *forwardedNextCaller `json:",omitempty"`
	}{1, projectUID, p.Actor, p.Principal.Holder, p.Principal.HolderInstanceUID, int64(p.TTL / time.Second), normalize(p.Filter.Labels), normalize(p.Filter.ExcludeLabels), caller})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

func validateForwardedNext(in *api.ClaimNextReadyIssueRequest) error {
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		return api.NewError(400, "validation", "next --claim on a spoke requires --idempotency-key", "", nil)
	}
	return nil
}

func enrollmentNextResponse(projectID int64, result db.ClaimResult, held bool) (*api.ClaimNextReadyIssueResponse, error) {
	out := &api.ClaimNextReadyIssueResponse{}
	out.Body.Events = []db.Event{}
	out.Body.Changed = result.Changed
	issue := result.Issue
	if issue.ID == 0 {
		return out, nil
	}
	out.Body.Held = held
	var eventUID, originalUID string
	if receipt := result.Receipt; receipt != nil {
		eventUID = receipt.AssignmentEventUID
		if held && result.RenewalEventUID != "" {
			originalUID, eventUID = eventUID, result.RenewalEventUID
		}
	} else if result.Event != nil {
		eventUID = result.Event.UID
	}
	if issue.ProjectID != projectID || eventUID == "" {
		return nil, claimNextUnavailable()
	}
	out.Body.Assignment = &api.ClaimNextAssignment{
		IssueUID: issue.UID, ProjectUID: issue.ProjectUID, Owner: issue.Owner,
		AssignmentExpiresOn: issue.AssignmentExpiresOn, EventUID: eventUID, OriginalEventUID: originalUID,
	}
	return out, nil
}
