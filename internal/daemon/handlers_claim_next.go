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
)

func claimNextReadyIssueHandler(cfg ServerConfig) func(context.Context, *api.ClaimNextReadyIssueRequest) (*api.ClaimNextReadyIssueResponse, error) {
	return func(ctx context.Context, in *api.ClaimNextReadyIssueRequest) (*api.ClaimNextReadyIssueResponse, error) {
		// Ordinary middleware authenticates this route. A keyless daemon cannot
		// treat an explicit enrollment credential as an anonymous local claim.
		if _, ok := PrincipalFromContext(ctx); !ok && in.Authorization != "" {
			return nil, api.NewError(403, "auth_invalid", "a local credential is required for this operation", "", nil)
		}
		ctx, principal, err := resolveClaimPrincipal(ctx, cfg, in.ProjectID, in.Authorization,
			api.ClaimActionBody{Holder: in.Body.Actor}, HostFederationOperation{}, false)
		if err != nil {
			return nil, err
		}
		ctx, err = authorizeHostProjectScope(ctx, []int64{in.ProjectID}, nil, false)
		if err != nil {
			return nil, err
		}
		project, err := activeProjectByID(ctx, cfg.DB, in.ProjectID)
		if err != nil {
			return nil, err
		}
		actor, err := attributedActor(ctx, principal.Holder)
		if err != nil {
			return nil, err
		}
		invalidLabel := func(label string) bool { return !db.ValidLabel(strings.ToLower(label)) }
		if slices.ContainsFunc(in.Body.Labels, invalidLabel) || slices.ContainsFunc(in.Body.ExcludeLabels, invalidLabel) {
			return nil, api.NewError(400, "validation", invalidLabelMessage, "", nil)
		}
		params := db.ClaimNextReadyParams{
			Actor: actor, Principal: principal.ClaimPrincipal,
			Filter: db.ReadyIssuesFilter{Labels: in.Body.Labels, ExcludeLabels: in.Body.ExcludeLabels,
				DefaultTimezone: cfg.defaultTimezone(), IssueScope: issueScopeFromContext(ctx)},
		}
		if in.Body.TTLSeconds != nil {
			params.TTL = time.Duration(*in.Body.TTLSeconds) * time.Second
		}
		result, err := claimNextReady(ctx, cfg, project, params, in.IdempotencyKey)
		if err != nil {
			return nil, err
		}
		if result.Changed {
			cfg.Publish().EventsByProject(result.Events)
		}
		events, _, err := scopedMutationEvents(ctx, cfg.DB, result.Events)
		if err != nil {
			return nil, err
		}
		out := &api.ClaimNextReadyIssueResponse{}
		out.Body.Events = nonNilEvents(events)
		out.Body.Changed = result.Changed
		if len(events) > 0 {
			out.Body.Event = &events[len(events)-1]
		}
		if result.Issue.ID != 0 {
			issues, err := hydrateIssueOuts(ctx, cfg.DB, params.Filter.DefaultTimezone, result.Issue.ProjectID, []db.Issue{result.Issue})
			if err != nil {
				return nil, internalAPIError(err)
			}
			addIssueWebURLs(cfg, issues)
			out.Body.Issue = &issues[0]
		}
		return out, nil
	}
}

func claimNextReady(ctx context.Context, cfg ServerConfig, project db.Project, p db.ClaimNextReadyParams, key string) (db.ClaimResult, error) {
	if key != "" {
		release, err := cfg.DB.AcquireIdempotencyLock(ctx, project.ID, "issue.assigned\x00"+key)
		if err != nil {
			return db.ClaimResult{}, internalAPIError(err)
		}
		defer func() { _ = release() }()
		p.IdempotencyKeyDigest = db.ClaimNextReadyKeyDigest(project.UID, key)
		p.IdempotencyFingerprint = claimNextFingerprint(p)
		match, err := cfg.DB.LookupIssueMutationIdempotency(ctx, project.ID, "issue.assigned", p.IdempotencyKeyDigest, time.Now().Add(-idempotencyWindow))
		if errors.Is(err, db.ErrNotFound) {
			return db.ClaimResult{}, claimNextUnavailable()
		}
		if err != nil {
			return db.ClaimResult{}, internalAPIError(err)
		}
		if match != nil {
			// A receipt can predate a switch to a spoke. Misses check authority
			// inside the selection transaction, but replay never enters it.
			binding, err := cfg.DB.FederationBindingByProject(ctx, project.ID)
			if err != nil && !errors.Is(err, db.ErrNotFound) {
				return db.ClaimResult{}, internalAPIError(err)
			}
			if binding.Enabled && binding.Role != db.FederationRoleHub {
				if !binding.PushEnabled {
					return db.ClaimResult{}, federationReadOnlyError(db.ErrFederatedReadOnly)
				}
				return db.ClaimResult{}, claimNextUnsupported()
			}
			return replayNextClaim(ctx, cfg.DB, project.ID, match, p.IdempotencyFingerprint)
		}
	}
	var result db.ClaimResult
	err := cfg.DB.RetryTransient(ctx, func() error {
		var err error
		result, err = cfg.DB.ClaimNextReady(ctx, project.ID, p)
		return err
	})
	if errors.Is(err, db.ErrFederatedSpokeUnsupported) {
		return db.ClaimResult{}, claimNextUnsupported()
	}
	if err != nil {
		if apiErr := federationReadOnlyError(err); apiErr != nil {
			return db.ClaimResult{}, apiErr
		}
		return db.ClaimResult{}, internalAPIError(err)
	}
	return result, nil
}

func claimNextUnsupported() error {
	return api.NewError(409, "federated_claim_next_unsupported", "cannot select and claim a ready issue on a spoke",
		"Run kata next --unowned, then kata claim <ref> --if-unowned --ttl <duration>. Use the same duration you requested.", nil)
}

func claimNextUnavailable() error {
	return api.NewError(409, "idempotency_unavailable", "the previously claimed issue is unavailable", "", nil)
}

func replayNextClaim(ctx context.Context, store db.Storage, projectID int64, match *db.IdempotencyMatch, fingerprint string) (db.ClaimResult, error) {
	current, err := store.IssueByUID(ctx, match.IssueUID, db.IncludeDeletedNo)
	if errors.Is(err, db.ErrNotFound) {
		return db.ClaimResult{}, claimNextUnavailable()
	}
	if err != nil {
		return db.ClaimResult{}, internalAPIError(err)
	}
	if match.Event.IssueUID == nil || *match.Event.IssueUID != current.UID || current.ID != match.IssueID {
		return db.ClaimResult{}, claimNextUnavailable()
	}
	if current.ProjectID != projectID || current.Status != "open" ||
		current.Owner == nil || *current.Owner != match.Event.Actor ||
		(current.AssignmentExpiresOn != nil && !current.AssignmentExpiresOn.After(time.Now())) {
		return db.ClaimResult{}, claimNextUnavailable()
	}
	// Reauthorize the current issue before even revealing a mismatch.
	ctx, err = authorizeHostProjectScope(ctx, []int64{current.ProjectID}, nil, false)
	if err == nil {
		_, err = activeProjectByID(ctx, store, current.ProjectID)
	}
	if err == nil {
		err = authorizeIssueScopedIssue(ctx, store, current)
	}
	if err != nil {
		if apiErr, ok := errors.AsType[*api.APIError](err); ok && apiErr.Status < 500 {
			return db.ClaimResult{}, claimNextUnavailable()
		}
		return db.ClaimResult{}, err
	}
	// The same actor may have acquired a new assignment since this receipt.
	changed, err := store.AssignmentChangedAfter(ctx, current.UID, match.Event.Actor, match.Event.ID)
	if err != nil {
		return db.ClaimResult{}, internalAPIError(err)
	}
	if changed {
		return db.ClaimResult{}, claimNextUnavailable()
	}
	if match.Fingerprint != fingerprint {
		return db.ClaimResult{}, api.NewError(409, "idempotency_mismatch", "idempotency key already used for a different claim", "", nil)
	}
	return db.ClaimResult{Issue: current}, nil
}

func claimNextFingerprint(p db.ClaimNextReadyParams) string {
	normalize := func(labels []string) []string {
		normalized := lowerAll(labels)
		slices.Sort(normalized)
		return slices.Compact(normalized)
	}
	encoded, _ := json.Marshal(struct {
		Version               int
		Actor, Holder         string
		TTLSeconds            int64
		Labels, ExcludeLabels []string
	}{1, p.Actor, p.Principal.Holder, int64(p.TTL / time.Second), normalize(p.Filter.Labels), normalize(p.Filter.ExcludeLabels)})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}
