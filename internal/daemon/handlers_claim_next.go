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
		result, err := claimNextReady(ctx, cfg, project, params, in.IdempotencyKey)
		if err != nil {
			return nil, err
		}
		if result.Changed {
			cfg.Publish().EventsByProject(result.Events)
		}
		events, _, err := scopedMutationEvents(ctx, cfg.DB, result.Events)
		if err != nil {
			return nil, claimNextResponseError(result.Issue.UID)
		}
		out := &api.ClaimNextReadyIssueResponse{}
		out.Body.Events = nonNilEvents(events)
		out.Body.Changed = result.Changed
		out.Body.Held = result.Changed || (result.AssignmentCurrent && nextClaimHeld(result.Issue, actor, time.Now()))
		if len(events) > 0 {
			out.Body.Event = &events[len(events)-1]
		}
		if result.Issue.ID != 0 {
			var issues []api.IssueOut
			err := cfg.DB.RetryTransient(ctx, func() error {
				var err error
				issues, err = hydrateIssueOuts(ctx, cfg.DB, params.Filter.DefaultTimezone, result.Issue.ProjectID, []db.Issue{result.Issue})
				return err
			})
			if err != nil {
				return nil, claimNextResponseError(result.Issue.UID)
			}
			addIssueWebURLs(cfg, issues)
			out.Body.Issue = &issues[0]
		}
		return out, nil
	}
}

func claimNextResponseError(uid string) error {
	return api.NewError(500, "internal", "claim recorded but issue details could not be loaded",
		"Check the current assignment with kata show "+uid+" before requesting more work.",
		map[string]any{"issue_uid": uid})
}

func claimNextReady(ctx context.Context, cfg ServerConfig, project db.Project, p db.ClaimNextReadyParams, key string) (db.ClaimResult, error) {
	if key != "" {
		p.IdempotencyKey = key
		fingerprint, err := claimNextFingerprint(project.UID, p)
		if err != nil {
			return db.ClaimResult{}, internalAPIError(err)
		}
		p.IdempotencyFingerprint = fingerprint
	}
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
	if err := authorizeNextClaimReplay(ctx, cfg.DB, project.ID, result, p.IdempotencyFingerprint); err != nil {
		return db.ClaimResult{}, err
	}
	return result, nil
}

func nextClaimHeld(issue db.Issue, actor string, now time.Time) bool {
	return issue.Status == "open" && issue.Owner != nil && *issue.Owner == actor &&
		issue.AssignmentExpiresOn != nil && issue.AssignmentExpiresOn.After(now)
}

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
	return api.NewError(409, "federated_claim_next_unsupported", "cannot select and claim a ready issue on a spoke",
		"Run "+preview.String()+", then kata claim <ref> --if-unowned --ttl <duration>"+scope+". Use the same duration you requested.", nil)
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

func claimNextFingerprint(projectUID string, p db.ClaimNextReadyParams) (string, error) {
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
	}{1, projectUID, p.Actor, p.Principal.Holder, p.Principal.HolderInstanceUID, int64(p.TTL / time.Second), normalize(p.Filter.Labels), normalize(p.Filter.ExcludeLabels)})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}
