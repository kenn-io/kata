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
		if principal.Enrollment {
			// Signing capabilities are alternatives. Require a second positive
			// decision, including host policy and the pull transaction fence.
			var read federationPrincipal
			ctx, read, err = authorizeFederationRequest(ctx, cfg, in.Authorization, in.ProjectID, "pull", operation)
			if err != nil {
				return nil, err
			}
			if principal.Federation == nil || read.EnrollmentID != principal.Federation.EnrollmentID || read.SpokeInstanceUID != principal.HolderInstanceUID || read.Actor != principal.Holder {
				return nil, federationCredentialDenied()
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
		budgetCtx, cancel := context.WithTimeout(ctx, forwardClaimBudget(ctx))
		defer cancel()
		finish, err := beginClaimFederationTransport(budgetCtx, cfg, project.ID)
		if err != nil {
			return nil, nextOffline("cannot coordinate claim with federation sync")
		}
		// Sync hooks acquire their own admission. The forwarder takes ownership
		// of this one when the binding is an enabled spoke.
		key := in.IdempotencyKey
		var namespace string
		if principal.Enrollment {
			defer finish()
			signed := ctx.Value(federationSigningAdmissionContextKey{}) != nil
			digest := in.Body.IdempotencyKeyDigest
			if (signed || digest != "") && digest != db.ClaimNextReadyKeyDigest(project.UID, in.IdempotencyKey) {
				return nil, api.NewError(400, "validation", "idempotency key does not match the signed body", "", nil)
			}
			if err := requireHubClaimBinding(ctx, cfg.DB, project.ID); err != nil {
				return nil, err
			}
			// HTTP header values cannot contain NUL. Keep local key space
			// distinct even for two enrollments with the same bound actor.
			namespace = "claimNextReadyIssue\x00" + project.UID + "\x00" + principal.HolderInstanceUID + "\x00"
			key = principal.HolderInstanceUID + "\x00" + key
		} else {
			binding, err := cfg.DB.FederationBindingByProject(budgetCtx, project.ID)
			if err != nil && !errors.Is(err, db.ErrNotFound) {
				finish()
				return nil, internalAPIError(err)
			}
			if binding.Enabled && binding.Role == db.FederationRoleSpoke {
				out, err := forwardNextClaim(budgetCtx, cfg, project, binding, principal.ClaimPrincipal, in, finish)
				if errors.Is(err, db.ErrFederatedSpokeUnsupported) {
					return nil, claimNextUnsupported(project.Name, params.Filter)
				}
				return out, err
			}
			defer finish()
			if binding.Enabled && binding.Role != db.FederationRoleHub {
				return nil, claimNextUnsupported(project.Name, params.Filter)
			}
		}

		result, err := claimNextReady(ctx, cfg, project, params, key, namespace)
		if err != nil {
			return nil, err
		}
		if result.Changed {
			cfg.Publish().EventsByProject(result.Events)
		}
		if principal.Enrollment {
			return enrollmentNextResponse(in.ProjectID, result)
		}
		return localNextResponse(ctx, cfg, result)
	}
}

func localNextResponse(ctx context.Context, cfg ServerConfig, result db.ClaimResult) (*api.ClaimNextReadyIssueResponse, error) {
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
		issues, err := hydrateIssueOuts(ctx, cfg.DB, cfg.defaultTimezone(), result.Issue.ProjectID, []db.Issue{result.Issue})
		if err != nil {
			return nil, internalAPIError(err)
		}
		addIssueWebURLs(cfg, issues)
		out.Body.Issue = &issues[0]
	}
	return out, nil
}

func claimNextReady(ctx context.Context, cfg ServerConfig, project db.Project, p db.ClaimNextReadyParams, key, namespace string) (db.ClaimResult, error) {
	if key != "" {
		release, err := cfg.DB.AcquireIdempotencyLock(ctx, project.ID, "issue.assigned\x00"+key)
		if err != nil {
			return db.ClaimResult{}, internalAPIError(err)
		}
		defer func() { _ = release() }()
		p.IdempotencyKeyDigest = db.ClaimNextReadyKeyDigest(project.UID, key)
		p.IdempotencyFingerprint = claimNextFingerprint(p, namespace)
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
				return db.ClaimResult{}, claimNextUnsupported(project.Name, p.Filter)
			}
			return replayNextClaim(ctx, cfg.DB, project.ID, match, p.IdempotencyFingerprint, namespace != "")
		}
	}
	var result db.ClaimResult
	err := cfg.DB.RetryTransient(ctx, func() error {
		var err error
		result, err = cfg.DB.ClaimNextReady(ctx, project.ID, p)
		return err
	})
	if errors.Is(err, db.ErrFederatedSpokeUnsupported) {
		return db.ClaimResult{}, claimNextUnsupported(project.Name, p.Filter)
	}
	if err != nil {
		if apiErr := federationReadOnlyError(err); apiErr != nil {
			return db.ClaimResult{}, apiErr
		}
		return db.ClaimResult{}, internalAPIError(err)
	}
	return result, nil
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

func nextClaimHeld(issue db.Issue, projectID int64, actor string) bool {
	return issue.ProjectID == projectID && issue.Status == "open" &&
		issue.Owner != nil && *issue.Owner == actor &&
		(issue.AssignmentExpiresOn == nil || issue.AssignmentExpiresOn.After(time.Now()))
}

func replayNextClaim(ctx context.Context, store db.Storage, projectID int64, match *db.IdempotencyMatch, fingerprint string, forwarded bool) (db.ClaimResult, error) {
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
	if !nextClaimHeld(current, projectID, match.Event.Actor) {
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
	// Resolve the spoke's pull position before checking continuity. A reclaim
	// during that read must invalidate the original receipt, even for the same actor.
	position := match.Event
	if forwarded {
		position, err = nextReplayPosition(ctx, store, projectID, current.UID, position)
		if err != nil {
			return db.ClaimResult{}, internalAPIError(err)
		}
	}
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
	return db.ClaimResult{Issue: current, Event: &position}, nil
}

func claimNextFingerprint(p db.ClaimNextReadyParams, namespace string) string {
	normalize := func(labels []string) []string {
		normalized := lowerAll(labels)
		slices.Sort(normalized)
		return slices.Compact(normalized)
	}
	encoded, _ := json.Marshal(struct {
		Version               int
		Actor, Holder         string
		Namespace             string `json:",omitempty"`
		TTLSeconds            int64
		Labels, ExcludeLabels []string
	}{1, p.Actor, p.Principal.Holder, namespace, int64(p.TTL / time.Second), normalize(p.Filter.Labels), normalize(p.Filter.ExcludeLabels)})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func validateForwardedNext(in *api.ClaimNextReadyIssueRequest) error {
	var missing []string
	if in.Body.TTLSeconds == nil {
		missing = append(missing, "--ttl")
	}
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		missing = append(missing, "--idempotency-key")
	}
	if len(missing) > 0 {
		return api.NewError(400, "validation", "next --claim on a spoke requires "+strings.Join(missing, " and "), "", nil)
	}
	return nil
}

func nextReplayPosition(ctx context.Context, store db.Storage, projectID int64, issueUID string, position db.Event) (db.Event, error) {
	const pageSize = 100
	for {
		page, err := store.EventsAfter(ctx, db.EventsAfterParams{
			ProjectID: projectID, IssueUID: issueUID, AfterID: position.ID,
			Types: []string{"issue.assignment_renewed"}, Limit: pageSize,
		})
		if err != nil {
			return db.Event{}, err
		}
		if len(page) > 0 {
			position = page[len(page)-1]
		}
		if len(page) < pageSize {
			return position, nil
		}
	}
}

func enrollmentNextResponse(projectID int64, result db.ClaimResult) (*api.ClaimNextReadyIssueResponse, error) {
	out := &api.ClaimNextReadyIssueResponse{}
	out.Body.Events = []db.Event{}
	out.Body.Changed = result.Changed
	issue := result.Issue
	if issue.ID == 0 {
		return out, nil
	}
	if issue.ProjectID != projectID || result.Event == nil {
		return nil, claimNextUnavailable()
	}
	out.Body.Assignment = &api.ClaimNextAssignment{IssueUID: issue.UID, ProjectUID: issue.ProjectUID, Owner: issue.Owner, AssignmentExpiresOn: issue.AssignmentExpiresOn, EventUID: result.Event.UID}
	return out, nil
}
