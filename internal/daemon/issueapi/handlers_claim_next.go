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
		// Ordinary middleware authenticates this route. A keyless daemon cannot
		// treat an explicit enrollment credential as an anonymous local claim.
		if _, ok := httpd.PrincipalFromContext(ctx); !ok && in.Authorization != "" {
			return nil, api.NewError(403, "auth_invalid", "a local credential is required for this operation", "", nil)
		}
		ctx, principal, err := httpd.ResolveClaimPrincipal(ctx, cfg, in.ProjectID, in.Authorization,
			api.ClaimActionBody{Holder: in.Body.Actor}, httpd.HostFederationOperation{}, false)
		if err != nil {
			return nil, err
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
		for _, labels := range [][]string{in.Body.Labels, in.Body.ExcludeLabels} {
			for i, label := range labels {
				labels[i] = strings.TrimSpace(label)
			}
		}
		invalidLabel := func(label string) bool { return !db.ValidLabel(strings.ToLower(label)) }
		if slices.ContainsFunc(in.Body.Labels, invalidLabel) || slices.ContainsFunc(in.Body.ExcludeLabels, invalidLabel) {
			return nil, api.NewError(400, "validation", db.InvalidLabelMessage, "", nil)
		}
		params := db.ClaimNextReadyParams{
			Actor: actor, Principal: principal.ClaimPrincipal,
			TTL: time.Duration(in.Body.TTLSeconds) * time.Second,
			Filter: db.ReadyIssuesFilter{Labels: in.Body.Labels, ExcludeLabels: in.Body.ExcludeLabels,
				DefaultTimezone: cfg.EffectiveTimezone(), IssueScope: httpd.IssueScopeFromContext(ctx)},
		}
		result, err := claimNextReady(ctx, cfg, project, params, in.IdempotencyKey)
		if err != nil {
			return nil, err
		}
		if result.Changed {
			cfg.Publish().EventsByProject(result.Events)
		}
		out := &api.ClaimNextReadyIssueResponse{}

		out.Body.Changed = result.Changed
		out.Body.Held = (result.Changed || result.AssignmentCurrent) && nextClaimHeld(result.Issue, actor, time.Now())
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
	return api.NewError(500, "internal", "the issue was claimed, but its details could not be loaded",
		"Run kata show "+uid+" to see who owns it before you claim more work.",
		map[string]any{"issue_uid": uid})
}

func claimNextReady(ctx context.Context, cfg httpd.Config, project db.Project, p db.ClaimNextReadyParams, key string) (db.ClaimResult, error) {
	if key != "" {
		p.IdempotencyKey = key
		fingerprint, err := claimNextFingerprint(project.UID, p)
		if err != nil {
			return db.ClaimResult{}, httpd.InternalAPIError(err)
		}
		p.IdempotencyFingerprint = fingerprint
	}
	result, err := cfg.DB.ClaimNextReady(ctx, project.ID, p)
	if errors.Is(err, db.ErrFederatedSpokeUnsupported) {
		return db.ClaimResult{}, api.NewError(409, "federated_claim_next_unsupported", "this project is a synced copy (a spoke); claim the next ready issue on its hub", "", nil)
	}
	if err != nil {
		if apiErr := httpd.FederationReadOnlyError(err); apiErr != nil {
			return db.ClaimResult{}, apiErr
		}
		return db.ClaimResult{}, httpd.InternalAPIError(err)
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
	ctx, err := httpd.AuthorizeHostProjectScope(ctx, []int64{current.ProjectID}, nil, false)
	if err == nil {
		_, err = httpd.ActiveProjectByID(ctx, store, current.ProjectID)
	}
	if err == nil {
		err = httpd.AuthorizeIssueScopedIssue(ctx, store, current)
	}
	if err != nil {
		if apiErr, ok := errors.AsType[*api.APIError](err); ok && apiErr.Status < 500 {
			return claimNextUnavailable()
		}
		return err
	}
	if result.ReplayFingerprint != fingerprint {
		return api.NewError(409, "idempotency_mismatch", "this idempotency key was already used with a different actor or options; repeat the original request or use a new key", "", nil)
	}
	return nil
}

func claimNextFingerprint(projectUID string, p db.ClaimNextReadyParams) (string, error) {
	normalize := func(labels []string) []string {
		normalized := make([]string, len(labels))
		for i, label := range labels {
			normalized[i] = strings.ToLower(label)
		}
		slices.Sort(normalized)
		return slices.Compact(normalized)
	}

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
