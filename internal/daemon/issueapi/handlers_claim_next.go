package issueapi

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
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

func claimNextReadyIssueHandler(cfg httpd.Config) func(context.Context, *api.ClaimNextReadyIssueRequest) (*api.ClaimNextReadyIssueResponse, error) {
	return func(ctx context.Context, in *api.ClaimNextReadyIssueRequest) (*api.ClaimNextReadyIssueResponse, error) {
		ctx, principal, err := httpd.ResolveClaimPrincipal(ctx, cfg, in.ProjectID, in.Authorization,
			api.ClaimActionBody{Holder: in.Body.Actor}, httpd.FederationTransportOperation("claimNextReadyIssue"), true)
		if err != nil {
			return nil, err
		}
		if principal.Enrollment {
			caps := strings.Split(principal.Federation.Capabilities, ",")
			if !slices.Contains(caps, "pull") || !slices.Contains(caps, "push") {
				return nil, api.NewError(403, "auth_invalid", "this enrollment needs the pull, push, and lease (claim) capabilities to claim the next issue", "", nil)
			}
		}
		ctx, err = httpd.AuthorizeHostProjectScope(ctx, []int64{in.ProjectID}, nil, false)
		if err != nil {
			return nil, err
		}
		project, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID)
		if err != nil {
			return nil, err
		}
		actor := strings.TrimSpace(principal.Holder)
		if principal.AuthenticatedHost {
			actor, err = httpd.AttributedActor(ctx, in.Body.Actor)
			if err != nil {
				return nil, err
			}
		}
		if err := httpd.ValidateActor(actor); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(slices.Concat(in.Body.Labels, in.Body.ExcludeLabels), func(label string) bool { return !db.ValidLabel(label) }) {
			return nil, api.NewError(400, "validation", db.InvalidLabelMessage, "", nil)
		}
		labels := slices.Compact(slices.Sorted(slices.Values(in.Body.Labels)))
		excluded := slices.Compact(slices.Sorted(slices.Values(in.Body.ExcludeLabels)))
		params := db.ClaimNextReadyParams{
			Actor: actor, Principal: principal.ClaimPrincipal,
			TTL: time.Duration(in.Body.TTLSeconds) * time.Second,
			Filter: db.ReadyIssuesFilter{Labels: labels, ExcludeLabels: excluded,
				DefaultTimezone: cfg.EffectiveTimezone(), IssueScope: httpd.IssueScopeFromContext(ctx)},
		}
		var spoke string
		if principal.Enrollment {
			spoke = principal.HolderInstanceUID
		}
		result, err := claimNextReady(ctx, cfg, project, params, spoke, in.IdempotencyKey)
		if errors.Is(err, db.ErrFederatedSpokeUnsupported) {
			if principal.Enrollment || params.Filter.IssueScope != nil {
				return nil, nextUnsupported()
			}
			return forwardNextClaim(ctx, cfg, project, in)
		}
		if err != nil {
			return nil, err
		}
		if result.Changed {
			cfg.Publish().EventsByProject(result.Events)
		}
		return nextClaimResponse(ctx, cfg, result, nextClaimHeld(result.Issue, actor, time.Now()))
	}
}

func nextClaimResponse(ctx context.Context, cfg httpd.Config, result db.ClaimResult, held bool) (*api.ClaimNextReadyIssueResponse, error) {
	out := &api.ClaimNextReadyIssueResponse{}
	out.Body.Changed = result.Changed
	out.Body.Held = held
	if result.Issue.ID != 0 {
		issues, err := hydrateIssueOuts(ctx, cfg.DB, cfg.EffectiveTimezone(), result.Issue.ProjectID, []db.Issue{result.Issue})
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		addIssueWebURLs(cfg, issues)
		out.Body.Issue = &issues[0]
	}
	return out, nil
}

func claimNextReady(ctx context.Context, cfg httpd.Config, project db.Project, p db.ClaimNextReadyParams, spoke, key string) (db.ClaimResult, error) {
	if key != "" {
		p.IdempotencyKey = key
		fingerprint, err := claimNextFingerprint(project.UID, spoke, p)
		if err != nil {
			return db.ClaimResult{}, httpd.InternalAPIError(err)
		}
		p.IdempotencyFingerprint = fingerprint
	}
	result, err := cfg.DB.ClaimNextReady(ctx, project.ID, p)
	if errors.Is(err, db.ErrFederatedSpokeUnsupported) {
		return db.ClaimResult{}, err
	}
	if err != nil {
		if apiErr := httpd.FederationReadOnlyError(err); apiErr != nil {
			return db.ClaimResult{}, apiErr
		}
		return db.ClaimResult{}, httpd.InternalAPIError(err)
	}
	// After leaving federation, only this spoke's own forwarded claims replay.
	// The name it was enrolled under can differ from the local actor.
	if result.ReplayFingerprint != "" && result.ReplayOrigin != cfg.DB.InstanceUID() {
		p.Actor, p.Principal.Holder = result.ReplayActor, result.ReplayActor
		p.IdempotencyFingerprint, err = claimNextFingerprint(project.UID, cfg.DB.InstanceUID(), p)
		if err != nil {
			return db.ClaimResult{}, httpd.InternalAPIError(err)
		}
	}
	if err := authorizeNextClaimReplay(ctx, cfg.DB, project.ID, result, p.IdempotencyFingerprint); err != nil {
		return db.ClaimResult{}, err
	}
	return result, nil
}

func nextClaimHeld(issue db.Issue, actor string, now time.Time) bool {
	return issue.Status == "open" && issue.Owner != nil && *issue.Owner == actor &&
		(issue.AssignmentExpiresOn == nil || issue.AssignmentExpiresOn.After(now))
}

func claimNextUnavailable() error {
	return api.NewError(409, "idempotency_unavailable", "the issue claimed with this idempotency key was deleted or moved, or you cannot access it", "", nil)
}

func authorizeNextClaimReplay(ctx context.Context, store db.Storage, projectID int64, result db.ClaimResult, fingerprint string) error {
	if result.ReplayFingerprint == "" {
		return nil
	}
	current := result.Issue
	if current.ID == 0 || current.ProjectID != projectID {
		return claimNextUnavailable()
	}
	// Reauthorize the current issue before even revealing a mismatch.
	if err := httpd.AuthorizeIssueScopedIssue(ctx, store, current); err != nil {
		if apiErr, ok := errors.AsType[*api.APIError](err); ok && apiErr.Status < 500 {
			return claimNextUnavailable()
		}
		return err
	}
	if result.ReplayFingerprint != fingerprint {
		return api.NewError(409, "idempotency_mismatch", "this idempotency key was already used with a different actor, options, or computer; repeat the original request or use a new key", "", nil)
	}
	return nil
}

// claimNextFingerprint identifies a request. spoke is the instance that
// forwarded it, or empty for a claim made on this daemon.
func claimNextFingerprint(projectUID, spoke string, p db.ClaimNextReadyParams) (string, error) {
	encoded, err := json.Marshal(struct {
		ProjectUID, Actor, Holder string
		TTLSeconds                int64
		Labels, ExcludeLabels     []string
		Spoke                     string `json:",omitzero"`
	}{projectUID, p.Actor, p.Principal.Holder, int64(p.TTL / time.Second), p.Filter.Labels, p.Filter.ExcludeLabels, spoke})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}
