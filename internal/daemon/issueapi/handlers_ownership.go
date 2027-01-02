package issueapi

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/httpurl"
)

func parseOwner(owner string) (string, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return "", api.NewError(400, "validation", "owner must be non-empty", "", nil)
	}
	return owner, nil
}

func registerOwnershipHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "assignIssue",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/actions/assign",
	}, func(ctx context.Context, in *api.AssignRequest) (*api.MutationResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		ifMatchRev, err := httpd.ParseOptionalIfMatchRevision(in.IfMatch)
		if err != nil {
			return nil, err
		}
		owner, err := parseOwner(in.Body.Owner)
		if err != nil {
			return nil, err
		}
		issue, err := httpd.ActiveIssueByRef(ctx, cfg.DB, in.ProjectID, in.Ref, db.IncludeDeletedNo)
		if err != nil {
			return nil, err
		}
		if err := claimapi.RequireFederatedIssueClaim(ctx, cfg, in.ProjectID, issue, actor); err != nil {
			return nil, err
		}
		updated, evt, changed, err := cfg.DB.UpdateOwnerGuarded(ctx, db.UpdateOwnerParams{
			IssueID: issue.ID, Owner: &owner, Actor: actor, IfMatchRev: ifMatchRev,
		})
		if err != nil {
			if conflict, ok := errors.AsType[*db.RevisionConflictError](err); ok {
				return nil, httpd.IssueRevisionConflictError(conflict.CurrentRevision)
			}
			if apiErr := httpd.FederationReadOnlyError(err); apiErr != nil {
				return nil, apiErr
			}
			return nil, httpd.InternalAPIError(err)
		}
		if changed && evt != nil {
			cfg.Publish().Event(evt.ProjectID, *evt)
		}
		evt, err = httpd.ScopedMutationEvent(ctx, cfg.DB, evt)
		if err != nil {
			return nil, err
		}
		out := &api.MutationResponse{}
		out.Body.Issue = updated
		out.Body.Event = evt
		out.Body.Changed = changed
		return out, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "unassignIssue",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/actions/unassign",
	}, func(ctx context.Context, in *api.UnassignRequest) (*api.MutationResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		ifMatchRev, err := httpd.ParseOptionalIfMatchRevision(in.IfMatch)
		if err != nil {
			return nil, err
		}
		var expectedOwner *string
		if in.Body.ExpectedOwner != nil {
			expected := strings.TrimSpace(*in.Body.ExpectedOwner)
			if expected == "" {
				return nil, api.NewError(400, "validation",
					"expected_owner must be non-empty when provided", "omit expected_owner for an unconditional unassign", nil)
			}
			expectedOwner = &expected
		}
		issue, err := httpd.ActiveIssueByRef(ctx, cfg.DB, in.ProjectID, in.Ref, db.IncludeDeletedNo)
		if err != nil {
			return nil, err
		}
		if err := claimapi.RequireFederatedIssueClaim(ctx, cfg, in.ProjectID, issue, actor); err != nil {
			return nil, err
		}
		updated, evt, changed, err := cfg.DB.UpdateOwnerGuarded(ctx, db.UpdateOwnerParams{
			IssueID: issue.ID, Actor: actor, ExpectedOwner: expectedOwner, IfMatchRev: ifMatchRev,
		})
		if err != nil {
			if conflict, ok := errors.AsType[*db.RevisionConflictError](err); ok {
				return nil, httpd.IssueRevisionConflictError(conflict.CurrentRevision)
			}
			if errors.Is(err, db.ErrOwnerMismatch) {
				var currentOwner any
				if updated.Owner != nil {
					currentOwner = *updated.Owner
				}
				return nil, api.NewError(409, "owner_mismatch",
					"issue owner does not match expected owner",
					"refresh issue state before retrying",
					map[string]any{"expected_owner": *expectedOwner, "current_owner": currentOwner})
			}
			if apiErr := httpd.FederationReadOnlyError(err); apiErr != nil {
				return nil, apiErr
			}
			return nil, httpd.InternalAPIError(err)
		}
		if changed && evt != nil {
			cfg.Publish().Event(evt.ProjectID, *evt)
		}
		evt, err = httpd.ScopedMutationEvent(ctx, cfg.DB, evt)
		if err != nil {
			return nil, err
		}
		out := &api.MutationResponse{}
		out.Body.Issue = updated
		out.Body.Event = evt
		out.Body.Changed = changed
		return out, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "claimIssue",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/actions/claim",
	}, func(ctx context.Context, in *api.ClaimRequest) (*api.ClaimResponse, error) {
		ctx, principal, err := httpd.ResolveClaimPrincipal(ctx, cfg, in.ProjectID, in.Authorization,
			api.ClaimActionBody{Holder: in.Body.Actor}, httpd.FederationTransportOperation("claimIssue"), true)
		if err != nil {
			return nil, err
		}
		issue, err := claimapi.LocateClaimIssue(ctx, cfg.DB, in.ProjectID, in.Ref)
		if err != nil {
			return nil, err
		}
		if issue.ProjectID != in.ProjectID {
			ctx, principal, err = httpd.ResolveClaimPrincipal(ctx, cfg, issue.ProjectID, in.Authorization,
				api.ClaimActionBody{Holder: in.Body.Actor}, httpd.FederationTransportOperation("claimIssue"), true)
			if err != nil {
				return nil, err
			}
		}
		ctx, err = httpd.AuthorizeHostProjectScope(ctx, []int64{issue.ProjectID}, nil, false)
		if err != nil {
			return nil, err
		}
		issue, err = httpd.ActiveIssueByRef(ctx, cfg.DB, issue.ProjectID, issue.UID, db.IncludeDeletedNo)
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
		if in.Body.Force && in.Body.IfUnowned {
			return nil, api.NewError(400, "validation",
				"force and if_unowned are mutually exclusive", "choose one claim mode", nil)
		}
		if principal.Enrollment && in.Body.TTLSeconds == nil {
			return nil, api.NewError(400, "validation",
				"federation claim credentials require ttl_seconds",
				"pass ttl_seconds to bound the assignment; enrollment claims cannot be permanent", nil)
		}
		if in.Body.TTLSeconds != nil {
			forwarded, handled, forwardErr := forwardTimedAssignmentClaim(ctx, cfg, in, issue, actor, principal)
			if handled {
				return forwarded, forwardErr
			}
		}
		if err := claimapi.RequireFederatedIssueClaimForPrincipal(ctx, cfg, issue.ProjectID, issue, principal.ClaimPrincipal); err != nil {
			return nil, err
		}

		handoffActor, err := claimHandoffActor(ctx, cfg, issue.ProjectID)
		if err != nil {
			return nil, err
		}

		var ttl time.Duration
		if in.Body.TTLSeconds != nil {
			ttl = time.Duration(*in.Body.TTLSeconds) * time.Second
		}
		attemptID := httpd.ClaimAttemptFromContext(ctx)
		attemptKey := httpd.CommittedClaimKey{IssueUID: issue.UID, Actor: actor}
		trackAttempt := in.Body.IfUnowned && in.Body.TTLSeconds != nil && attemptID != ""
		var unlockClaim func()
		if trackAttempt {
			var lockErr error
			unlockClaim, lockErr = cfg.ForwardedClaims.LockClaim(ctx, attemptKey)
			if lockErr != nil {
				return nil, lockErr
			}
		}
		releaseClaimLock := func() {
			if unlockClaim != nil {
				unlockClaim()
				unlockClaim = nil
			}
		}
		defer releaseClaimLock()

		var result db.ClaimResult
		err = cfg.DB.RetryTransient(ctx, func() error {
			var err error
			result, err = cfg.DB.ClaimOwner(ctx, db.ClaimOwnerParams{
				IssueID: issue.ID, Actor: actor, Force: in.Body.Force, IfUnowned: in.Body.IfUnowned,
				TTL: ttl, Now: time.Now().UTC(), HandoffActor: handoffActor,
			})
			return err
		})
		if errors.Is(err, db.ErrIssueClosed) {
			releaseClaimLock()
			return nil, api.NewError(409, "issue_closed",
				"issue is closed and cannot be claimed",
				fmt.Sprintf("run kata reopen %s only if there is work left; use kata assign to change who owned a closed issue", issue.ShortID),
				map[string]any{"status": "closed"})
		}
		if errors.Is(err, db.ErrAlreadyAssigned) {
			expiry := result.Issue.AssignmentExpiresOn
			ownsTimedClaim := expiry != nil && result.CurrentOwner != nil && *result.CurrentOwner == actor
			if trackAttempt && ownsTimedClaim {
				if committedEvents, matched := cfg.ForwardedClaims.MatchCommitted(
					attemptKey, attemptID, principal.HolderInstanceUID,
					*expiry, time.Now().UTC(),
				); matched {
					releaseClaimLock()
					claimEvents, _, scopeErr := httpd.ScopedMutationEvents(ctx, cfg.DB, committedEvents)
					if scopeErr != nil {
						return nil, scopeErr
					}
					var claimEvent *db.Event
					if len(claimEvents) > 0 {
						claimEvent = &claimEvents[len(claimEvents)-1]
					}
					out := &api.ClaimResponse{}
					out.Body.Issue = result.Issue
					out.Body.Event = claimEvent
					out.Body.Events = claimapi.NonNilEvents(claimEvents)
					out.Body.Changed = false
					if principal.Enrollment {
						shapeEnrollmentClaimResponse(&out.Body)
					}
					return out, nil
				}
			}
			releaseClaimLock()
			currentOwner := "unknown"
			if result.CurrentOwner != nil {
				currentOwner = *result.CurrentOwner
			}
			message := fmt.Sprintf("issue is already assigned to %s", currentOwner)
			details := map[string]any{"current_owner": currentOwner}
			if expiry != nil {
				message += " until " + expiry.UTC().Format(time.RFC3339Nano)
				details["assignment_expires_on"] = expiry
			}
			hint := "use --force to reassign"
			if in.Body.IfUnowned {
				hint = "choose another issue or check kata status <ref>"
				if ownsTimedClaim {
					hint = "choose another issue; if this session made the claim, omit --if-unowned and pass --ttl to renew it"
				}
			}
			return nil, api.NewError(409, "already_claimed", message, hint, details)
		}
		if err != nil {
			releaseClaimLock()
			return nil, httpd.InternalAPIError(err)
		}

		if result.Changed {
			if trackAttempt && len(result.Events) > 0 && result.Issue.AssignmentExpiresOn != nil {
				cfg.ForwardedClaims.RecordCommitted(
					attemptKey, attemptID, principal.HolderInstanceUID,
					*result.Issue.AssignmentExpiresOn, result.Events, time.Now().UTC(),
				)
			}
			releaseClaimLock()
			cfg.Publish().EventsByProject(result.Events)
		} else {
			releaseClaimLock()
		}
		var replayEvents []db.Event
		if principal.Enrollment && result.Event != nil && result.Event.Type == "issue.assignment_renewed" {
			replayEvents, err = assignmentReplayEvents(ctx, cfg.DB, result.Issue, *result.Event)
			if err != nil {
				return nil, httpd.InternalAPIError(err)
			}
		}
		claimEvents, _, err := httpd.ScopedMutationEvents(ctx, cfg.DB, result.Events)
		if err != nil {
			return nil, err
		}
		var claimEvent *db.Event
		if len(claimEvents) > 0 {
			claimEvent = &claimEvents[len(claimEvents)-1]
		}

		out := &api.ClaimResponse{}
		out.Body.Issue = result.Issue
		out.Body.Event = claimEvent
		out.Body.Events = claimapi.NonNilEvents(claimEvents)
		out.Body.ReplayEvents = replayEvents
		out.Body.Changed = result.Changed
		out.Body.PreviousOwner = result.PreviousOwner
		if principal.Enrollment {
			shapeEnrollmentClaimResponse(&out.Body)
		}
		return out, nil
	})
}

// enrollmentAssignmentEventTypes lists the event types whose payloads carry
// only assignment state (owner, expiry, timestamps). Every other event type
// such as issue.created, issue.snapshot, or issue.updated carries project
// content that claim-only federation enrollments have no read authority over.
var enrollmentAssignmentEventTypes = map[string]bool{
	"issue.assigned":           true,
	"issue.unassigned":         true,
	"issue.assignment_renewed": true,
	"issue.assignment_expired": true,
}

// shapeEnrollmentClaimResponse projects a claim response down to what a
// claim-only federation enrollment may see. Enrollment principals hold
// write-shaped authority (bounded timed assignment) without read authority
// over project content, so the response keeps assignment state and stable
// identifiers only: the issue is reduced to its identity and assignment
// fields, and event lists are restricted to assignment lifecycle events. The
// spoke consumes the assignment events, then reloads the issue from its own
// replicated database; direct enrollment callers get the same assignment-only
// view. Local, identity, and full-authority callers keep the unshaped
// response.
func shapeEnrollmentClaimResponse(body *api.ClaimResponseBody) {
	body.Issue = db.Issue{
		UID:                 body.Issue.UID,
		ProjectID:           body.Issue.ProjectID,
		ProjectUID:          body.Issue.ProjectUID,
		ShortID:             body.Issue.ShortID,
		Owner:               body.Issue.Owner,
		AssignmentExpiresOn: body.Issue.AssignmentExpiresOn,
		UpdatedAt:           body.Issue.UpdatedAt,
	}
	body.Events = assignmentEventsForEnrollment(body.Events)
	body.ReplayEvents = assignmentEventsForEnrollment(body.ReplayEvents)
	if body.Event != nil && !enrollmentAssignmentEventTypes[body.Event.Type] {
		body.Event = nil
	}
}

// assignmentEventsForEnrollment drops every non-assignment event. It always
// returns a non-nil slice so the claim response's required events array
// survives filtering.
func assignmentEventsForEnrollment(events []db.Event) []db.Event {
	filtered := make([]db.Event, 0, len(events))
	for _, event := range events {
		if enrollmentAssignmentEventTypes[event.Type] {
			filtered = append(filtered, event)
		}
	}
	return filtered
}

var assignmentReplayEventTypes = []string{
	"issue.assigned", "issue.unassigned",
	"issue.assignment_renewed", "issue.assignment_expired",
}

func assignmentReplayEvents(
	ctx context.Context,
	store db.Storage,
	issue db.Issue,
	final db.Event,
) ([]db.Event, error) {
	const pageSize = 1000
	events := make([]db.Event, 0)
	for afterID := int64(0); ; {
		page, err := store.EventsAfter(ctx, db.EventsAfterParams{
			AfterID: afterID, ProjectID: issue.ProjectID, ThroughID: final.ID,
			IssueUID: issue.UID, Types: assignmentReplayEventTypes, Limit: pageSize,
		})
		if err != nil {
			return nil, err
		}
		events = append(events, page...)
		if len(page) < pageSize {
			break
		}
		afterID = page[len(page)-1].ID
	}
	sort.SliceStable(events, func(i, j int) bool {
		left, right := events[i], events[j]
		if left.HLCPhysicalMS != right.HLCPhysicalMS {
			return left.HLCPhysicalMS < right.HLCPhysicalMS
		}
		if left.HLCCounter != right.HLCCounter {
			return left.HLCCounter < right.HLCCounter
		}
		if left.OriginInstanceUID != right.OriginInstanceUID {
			return left.OriginInstanceUID < right.OriginInstanceUID
		}
		return left.UID < right.UID
	})

	finalIndex := -1
	anchorIndex := -1
	for i, event := range events {
		if event.UID == final.UID {
			finalIndex = i
			break
		}
		// Only an event the enrollment may receive can anchor its replay.
		// A newer content snapshot must not cut off the assignment history.
		if event.Type == "issue.assigned" || event.Type == "issue.unassigned" {
			anchorIndex = i
		}
	}
	if finalIndex < 0 {
		return nil, fmt.Errorf("assignment renewal event %s not found in replay window", final.UID)
	}
	if anchorIndex < 0 {
		anchorIndex = 0
	}
	return append([]db.Event(nil), events[anchorIndex:finalIndex]...), nil
}

func forwardTimedAssignmentClaim(
	ctx context.Context,
	cfg httpd.Config,
	in *api.ClaimRequest,
	issue db.Issue,
	actor string,
	principal httpd.ClaimPrincipal,
) (*api.ClaimResponse, bool, error) {
	startedAt := time.Now()
	budget := httpd.ForwardClaimBudget(ctx)
	claimCtx, cancelClaim := context.WithTimeout(ctx, budget)
	defer cancelClaim()

	finishTransport, err := claimapi.BeginClaimFederationTransport(claimCtx, cfg, issue.ProjectID)
	if err != nil {
		if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		if claimCtx.Err() != nil {
			projectName := claimProjectLabel(claimCtx, cfg.DB, issue.ProjectID)
			return nil, true, claimTimeoutError(ctx, cfg, "federation_transport", projectName, "", startedAt, budget, false, err)
		}
		return nil, true, err
	}
	defer finishTransport()

	binding, err := cfg.DB.FederationBindingByProject(claimCtx, issue.ProjectID)
	if errors.Is(err, db.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		if claimCtx.Err() != nil {
			projectName := claimProjectLabel(claimCtx, cfg.DB, issue.ProjectID)
			return nil, true, claimTimeoutError(ctx, cfg, "federation_transport", projectName, "", startedAt, budget, false, err)
		}
		return nil, true, httpd.InternalAPIError(err)
	}
	if !binding.Enabled || binding.Role != db.FederationRoleSpoke {
		return nil, false, nil
	}
	if !binding.PushEnabled {
		// A pull-only spoke cannot write to the hub. Fall through to the
		// ordinary claim gate, which returns the standard federated_read_only
		// error instead of forwarding a local-only write.
		return nil, false, nil
	}

	projectName := claimProjectLabel(claimCtx, cfg.DB, issue.ProjectID)
	hubHost := hubHostLabel(binding.HubURL)
	canonicalHub := canonicalHubURL(binding.HubURL)

	httpd.SetRequestProgress(ctx, "claimIssue", "hub_client",
		fmt.Sprintf("preparing hub connection to %s for project %s", hubHost, projectName),
		projectName, hubHost)
	remote, cred, err := claimapi.ClaimForwardClientWithTimeout(claimCtx, cfg, binding, 0)
	if err != nil {
		if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		if claimCtx.Err() != nil {
			return nil, true, claimTimeoutError(ctx, cfg, "hub_client", projectName, hubHost, startedAt, budget, false, err)
		}
		return nil, true, err
	}
	if binding.RelayConfig == nil && cfg.FederationPushPending != nil {
		kept, err := cfg.DB.FederationKeptIssue(claimCtx, binding.ProjectID, issue.UID)
		if err != nil {
			if ctx.Err() != nil {
				return nil, true, ctx.Err()
			}
			if claimCtx.Err() != nil {
				return nil, true, claimTimeoutError(ctx, cfg, "push_pending", projectName, hubHost, startedAt, budget, false, err)
			}
			return nil, true, httpd.InternalAPIError(err)
		}
		if !kept {
			targetID, err := db.PendingFederationMaterializingEventID(claimCtx, cfg.DB, binding.ProjectID, binding.PushCursorEventID, issue.UID)
			if err != nil {
				if ctx.Err() != nil {
					return nil, true, ctx.Err()
				}
				if claimCtx.Err() != nil {
					return nil, true, claimTimeoutError(ctx, cfg, "push_pending", projectName, hubHost, startedAt, budget, false, err)
				}
				return nil, true, httpd.InternalAPIError(err)
			}
			if targetID > 0 {
				// The push includes earlier events in ID order, stops after the
				// target, and shares this claim's single deadline.
				pushDetail := fmt.Sprintf("waiting on hub %s to ingest pending events for project %s", hubHost, projectName)
				httpd.SetRequestProgress(ctx, "claimIssue", "push_pending", pushDetail, projectName, hubHost)
				pushErr := cfg.FederationPushPending(db.WithFederationPushThrough(claimCtx, targetID), binding, cred)
				if err := ctx.Err(); err != nil {
					return nil, true, err
				}
				if claimCtx.Err() != nil {
					if busy := httpd.SyncHubBusy(pushErr, binding.HubURL); busy != nil {
						httpd.LogSlowForwardClaim(ctx, cfg, "push_pending", pushDetail, projectName, hubHost, startedAt, budget, false, pushErr)
						return nil, true, busy
					}
					return nil, true, claimTimeoutError(ctx, cfg, "push_pending", projectName, hubHost, startedAt, budget, false, pushErr)
				}
				current, routeErr := cfg.DB.FederationBindingByProject(claimCtx, issue.ProjectID)
				if err := ctx.Err(); err != nil {
					return nil, true, err
				}
				if claimCtx.Err() != nil {
					return nil, true, claimTimeoutError(ctx, cfg, "push_pending", projectName, hubHost, startedAt, budget, false, routeErr)
				}
				if routeErr != nil || !claimapi.SameDocbankForwardRoute(current, binding) {
					return nil, true, api.NewError(http.StatusServiceUnavailable, "federation_offline",
						fmt.Sprintf("federation route changed for project %s while pushing pending events; claim was not sent", projectName),
						"retry the claim after federation sync settles",
						map[string]any{"leg": "push_pending", "project": projectName, "hub": hubHost, "sent": false})
				}
				pending, err := claimapi.PendingPushMayMaterializeIssue(claimCtx, cfg.DB, current, issue.UID)
				if err := ctx.Err(); err != nil {
					return nil, true, err
				}
				if claimCtx.Err() != nil {
					return nil, true, claimTimeoutError(ctx, cfg, "push_pending", projectName, hubHost, startedAt, budget, false, err)
				}
				if err != nil {
					return nil, true, httpd.InternalAPIError(err)
				}
				if pending {
					if busy := httpd.SyncHubBusy(pushErr, binding.HubURL); busy != nil {
						return nil, true, busy
					}
					return nil, true, api.NewError(http.StatusServiceUnavailable, "federation_offline",
						fmt.Sprintf("failed to push pending events for project %s to hub %s; claim was not sent", projectName, hubHost),
						"retry once federation sync catches up",
						map[string]any{"leg": "push_pending", "project": projectName, "hub": hubHost, "sent": false})
				}
			}
		}
	}

	body := in.Body
	body.Actor = actor
	attemptKey := httpd.ClaimAttemptKey{
		IssueUID:          issue.UID,
		Actor:             actor,
		CallerInstanceUID: principal.HolderInstanceUID,
	}
	var ttl time.Duration
	if body.TTLSeconds != nil {
		ttl = time.Duration(*body.TTLSeconds) * time.Second
	}
	incomingAttempt := httpd.ClaimAttemptFromContext(ctx)
	var attemptID string
	managePending := body.IfUnowned && ttl > 0 && incomingAttempt == ""
	if managePending {
		unlockForward, lockErr := cfg.ForwardedClaims.LockForward(claimCtx, attemptKey)
		if lockErr != nil {
			if ctx.Err() != nil {
				return nil, true, ctx.Err()
			}
			return nil, true, claimTimeoutError(ctx, cfg, "hub_claim", projectName, hubHost, startedAt, budget, false, lockErr)
		}
		defer unlockForward()
	}
	if body.IfUnowned && ttl > 0 {
		if incomingAttempt != "" {
			// Downstream spoke forwarded its own attempt ID through this relay:
			// namespace it under the authenticated downstream instance so
			// competing spokes sharing an actor never collide.
			attemptID = httpd.RelayAttemptID(principal.HolderInstanceUID, incomingAttempt)
		} else {
			attemptID = cfg.ForwardedClaims.AttemptFor(attemptKey, canonicalHub, time.Now().UTC())
		}
	}

	claimDetail := fmt.Sprintf("waiting on hub %s to confirm timed claim for project %s", hubHost, projectName)
	httpd.SetRequestProgress(ctx, "claimIssue", "hub_claim", claimDetail, projectName, hubHost)
	forwarded, sent, err := sendForwardedClaim(claimCtx, remote, cred.HubProjectID, issue.UID, body, attemptID)
	if err != nil {
		now := time.Now().UTC()
		if managePending && attemptID != "" && sent && claimapi.IsAmbiguousClaimError(err) {
			cfg.ForwardedClaims.RecordPending(attemptKey, attemptID, canonicalHub, ttl, now)
		} else if managePending && claimapi.IsDefinitiveClaimRejection(err) {
			cfg.ForwardedClaims.CompleteAttempt(attemptKey, attemptID, ttl, now)
		}
		if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		if claimCtx.Err() != nil {
			if busy := httpd.ForwardedHubBusy(err); busy != nil {
				httpd.LogSlowForwardClaim(ctx, cfg, "hub_claim", claimDetail, projectName, hubHost, startedAt, budget, sent, err)
				return nil, true, busy
			}
			return nil, true, claimTimeoutError(ctx, cfg, "hub_claim", projectName, hubHost, startedAt, budget, sent, err)
		}
		if statusErr, ok := errors.AsType[*claimapi.ClaimHubStatusError](err); ok &&
			statusErr.StatusCode == http.StatusConflict &&
			claimapi.HubStatusErrorCode(statusErr) == "claim_denied" {
			// Best-effort cache of the holding lease so subsequent ready/next calls skip it.
			_ = claimapi.RefreshCachedClaimStatus(claimCtx, cfg, remote, cred.HubProjectID, binding.ProjectID, issue.UID)
		}
		return nil, true, assignmentClaimForwardError(err)
	}
	if forwarded.Issue.ProjectUID != "" && forwarded.Issue.ProjectUID != binding.HubProjectUID {
		moveDetail := fmt.Sprintf("waiting on hub %s to sync moved destination project for %s", hubHost, projectName)
		httpd.SetRequestProgress(ctx, "claimIssue", "sync_moved_destination", moveDetail, projectName, hubHost)
		if err := syncForwardedAssignmentDestination(claimCtx, cfg, binding, issue.UID, forwarded.Issue.ProjectUID); err != nil {
			if managePending && attemptID != "" {
				cfg.ForwardedClaims.RecordPending(attemptKey, attemptID, canonicalHub, ttl, time.Now().UTC())
			}
			if ctx.Err() != nil {
				return nil, true, ctx.Err()
			}
			if claimCtx.Err() != nil {
				return nil, true, claimTimeoutError(ctx, cfg, "sync_moved_destination", projectName, hubHost, startedAt, budget, true, err)
			}
			return nil, true, markPostCommitClaimError(err)
		}
	}
	httpd.SetRequestProgress(ctx, "claimIssue", "apply_local",
		fmt.Sprintf("applying confirmed hub claim locally for project %s", projectName),
		projectName, hubHost)
	response, err := claimapi.ApplyForwardedAssignmentClaim(claimCtx, cfg, issue.ProjectID, issue.UID, forwarded)
	if err != nil {
		if managePending && attemptID != "" {
			cfg.ForwardedClaims.RecordPending(attemptKey, attemptID, canonicalHub, ttl, time.Now().UTC())
		}
		if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		if claimCtx.Err() != nil {
			return nil, true, claimTimeoutError(ctx, cfg, "apply_local", projectName, hubHost, startedAt, budget, true, err)
		}
		return nil, true, markPostCommitClaimError(claimapi.StoreAPIError(err))
	}
	if managePending {
		cfg.ForwardedClaims.CompleteAttempt(attemptKey, attemptID, ttl, time.Now().UTC())
	}
	// The hub responded, so an earlier refresh failure should not suppress status.
	_ = cfg.DB.ClearClaimStatusRefreshError(claimCtx, issue.ProjectID, issue.UID)
	return response, true, nil
}

func sendForwardedClaim(
	ctx context.Context,
	remote *claimapi.ClaimHubClient,
	hubProjectID int64,
	issueUID string,
	body api.ClaimRequestBody,
	attemptID string,
) (api.ClaimResponseBody, bool, error) {
	var sent atomic.Bool
	traceCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteHeaders: func() {
			sent.Store(true)
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				sent.Store(true)
			}
		},
	})
	forwarded, err := remote.ClaimIssue(traceCtx, hubProjectID, issueUID, body, attemptID)
	return forwarded, sent.Load(), err
}

func claimProjectLabel(ctx context.Context, store db.Storage, projectID int64) string {
	if ctx.Err() != nil {
		return fmt.Sprintf("project %d", projectID)
	}
	project, err := store.ProjectByID(ctx, projectID)
	if err == nil && strings.TrimSpace(project.Name) != "" {
		return project.Name
	}
	return fmt.Sprintf("project %d", projectID)
}

func hubHostLabel(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err == nil && strings.TrimSpace(parsed.Host) != "" {
		return parsed.Host
	}
	return strings.TrimSpace(rawURL)
}

func canonicalHubURL(rawURL string) string {
	if canonical, err := httpurl.CanonicalHTTPBaseURL(rawURL); err == nil {
		return canonical
	}
	return strings.TrimRight(strings.TrimSpace(rawURL), "/")
}

func claimTimeoutError(
	ctx context.Context,
	cfg httpd.Config,
	leg, projectName, hubHost string,
	startedAt time.Time,
	budget time.Duration,
	sent bool,
	cause error,
) error {
	var msg, hint string
	if !sent {
		switch leg {
		case "federation_transport":
			msg = fmt.Sprintf("timed out waiting for federation sync lock on project %s; claim was not sent", projectName)
			hint = "retry shortly, or raise KATA_HTTP_TIMEOUT"
		case "hub_client":
			msg = fmt.Sprintf("timed out preparing hub connection to %s for project %s; claim was not sent", hubHost, projectName)
			hint = "retry shortly, or raise KATA_HTTP_TIMEOUT"
		case "push_pending":
			msg = fmt.Sprintf("timed out waiting on hub %s to ingest pending events for project %s; claim was not sent", hubHost, projectName)
			hint = "retry once federation sync catches up, or raise KATA_HTTP_TIMEOUT"
		default:
			msg = fmt.Sprintf("timed out connecting to hub %s for timed claim on project %s; claim was not sent", hubHost, projectName)
			hint = "retry shortly, or raise KATA_HTTP_TIMEOUT"
		}
		httpd.LogSlowForwardClaim(ctx, cfg, leg, msg, projectName, hubHost, startedAt, budget, false, cause)
		data := map[string]any{"leg": leg, "project": projectName, "sent": false}
		if hubHost != "" {
			data["hub"] = hubHost
		}
		return api.NewError(http.StatusServiceUnavailable, "federation_offline", msg, hint, data)
	}
	switch leg {
	case "sync_moved_destination":
		msg = fmt.Sprintf("timed out waiting on hub %s to sync moved destination project for %s; claim result is pending", hubHost, projectName)
	case "apply_local":
		msg = fmt.Sprintf("timed out applying confirmed hub claim locally for project %s; claim result is pending", projectName)
	default:
		msg = fmt.Sprintf("timed out waiting on hub %s to confirm timed claim for project %s; claim result is pending", hubHost, projectName)
	}
	hint = "retry the same claim command shortly, or raise KATA_HTTP_TIMEOUT"
	httpd.LogSlowForwardClaim(ctx, cfg, leg, msg, projectName, hubHost, startedAt, budget, true, cause)
	data := map[string]any{"leg": leg, "project": projectName, "sent": true, "pending": true}
	if hubHost != "" {
		data["hub"] = hubHost
	}
	return api.NewError(http.StatusGatewayTimeout, api.CodeClaimPending, msg, hint, data)
}

func syncForwardedAssignmentDestination(
	ctx context.Context,
	cfg httpd.Config,
	sourceBinding db.FederationBinding,
	issueUID string,
	destinationUID string,
) error {
	ctx, err := httpd.AuthorizeHostProjectScope(ctx, nil, []string{destinationUID}, false)
	if err != nil {
		return err
	}
	destination, err := httpd.ActiveProjectByUID(ctx, cfg.DB, destinationUID)
	if err != nil {
		return err
	}
	binding, err := cfg.DB.FederationBindingByProject(ctx, destination.ID)
	if errors.Is(err, db.ErrNotFound) {
		return api.NewError(http.StatusNotFound, "not_found", "resource not found", "", nil)
	}
	if err != nil {
		return httpd.InternalAPIError(err)
	}
	if binding.Role != db.FederationRoleSpoke || !binding.Enabled || binding.HubProjectUID != destinationUID {
		return api.NewError(http.StatusNotFound, "not_found", "resource not found", "", nil)
	}
	sourceBase, err := httpurl.CanonicalHTTPBaseURL(sourceBinding.HubURL)
	if err != nil {
		return api.NewError(http.StatusConflict, "federation_project_moved",
			"the moved issue is not available through this federation connection", "", nil)
	}
	destinationBase, err := httpurl.CanonicalHTTPBaseURL(binding.HubURL)
	if err != nil || sourceBase != destinationBase {
		return api.NewError(http.StatusConflict, "federation_project_moved",
			"the moved issue is not available through this federation connection", "", nil)
	}
	credentials := cfg.FederationCredentialStore()
	credential, found, err := credentials.FederationCredential(ctx, destination.UID)
	if err != nil {
		return httpd.InternalAPIError(err)
	}
	if !found || strings.TrimSpace(credential.Token) == "" {
		return api.NewError(http.StatusServiceUnavailable, "federation_offline",
			"destination federation pull credentials are unavailable", "",
			map[string]any{"leg": "sync_moved_destination", "sent": true, "pending": true})
	}
	credentialBase, err := httpurl.CanonicalHTTPBaseURL(credential.HubURL)
	if err != nil || credentialBase != destinationBase || credential.HubProjectID != binding.HubProjectID {
		return api.NewError(http.StatusServiceUnavailable, "federation_offline",
			"destination federation credentials do not match the joined project", "",
			map[string]any{"leg": "sync_moved_destination", "sent": true, "pending": true})
	}
	if cfg.FederationPullOnce == nil {
		return api.NewError(http.StatusServiceUnavailable, "federation_offline",
			"synchronous federation pull is unavailable", "",
			map[string]any{"leg": "sync_moved_destination", "sent": true, "pending": true})
	}
	credential = config.FederationTransportCredential(
		binding.HubURL, binding.HubProjectID, binding.AllowInsecure, credential,
	)
	for {
		current, err := cfg.DB.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
		if err == nil {
			if current.ProjectID == destination.ID {
				return nil
			}
			if current.ProjectID != sourceBinding.ProjectID {
				return api.NewError(http.StatusConflict, "federation_project_moved",
					"the issue moved again while claim recovery was running", "retry the claim against its current project", nil)
			}
		} else if !errors.Is(err, db.ErrNotFound) {
			return httpd.InternalAPIError(err)
		}

		currentBinding, err := cfg.DB.FederationBindingByProject(ctx, destination.ID)
		if err != nil {
			return httpd.InternalAPIError(err)
		}
		previousCursor := currentBinding.PullCursorEventID
		if err := cfg.FederationPullOnce(ctx, currentBinding, credential); err != nil {
			return api.NewError(http.StatusBadGateway, "federation_pull_failed",
				"could not synchronize the moved issue's destination project", "retry the claim after federation sync succeeds", nil)
		}
		current, err = cfg.DB.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
		if err == nil && current.ProjectID == destination.ID {
			return nil
		}
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return httpd.InternalAPIError(err)
		}
		if err == nil && current.ProjectID != sourceBinding.ProjectID {
			return api.NewError(http.StatusConflict, "federation_project_moved",
				"the issue moved again while claim recovery was running", "retry the claim against its current project", nil)
		}
		afterBinding, err := cfg.DB.FederationBindingByProject(ctx, destination.ID)
		if err != nil {
			return httpd.InternalAPIError(err)
		}
		if afterBinding.PullCursorEventID <= previousCursor {
			return api.NewError(http.StatusBadGateway, "federation_pull_failed",
				"destination federation sync made no progress before materializing the moved issue", "retry the claim after federation sync succeeds", nil)
		}
	}
}

func markPostCommitClaimError(err error) error {
	apiErr, ok := errors.AsType[*api.APIError](err)
	if !ok || apiErr == nil {
		return err
	}
	data := make(map[string]any, len(apiErr.Data)+2)
	maps.Copy(data, apiErr.Data)
	data["sent"] = true
	data["pending"] = true
	return api.NewError(apiErr.Status, apiErr.Code, apiErr.Message, apiErr.Hint, data)
}

func assignmentClaimForwardError(err error) error {
	if statusErr, ok := errors.AsType[*claimapi.ClaimHubStatusError](err); ok {
		var envelope api.ErrorEnvelope
		if json.Unmarshal([]byte(statusErr.Body), &envelope) == nil && envelope.Error.Code != "" {
			return api.NewError(statusErr.StatusCode, envelope.Error.Code, envelope.Error.Message,
				envelope.Error.Hint, map[string]any(envelope.Error.Data))
		}
	}
	return claimapi.ClaimForwardError(err)
}

// claimHandoffActor names whose assignments a claim may take over: the task
// page's, when the claim comes from this computer to a daemon that
// authenticates no callers and the project is not shared with other computers.
// Everywhere else an assigned owner keeps others out.
func claimHandoffActor(ctx context.Context, cfg httpd.Config, projectID int64) (string, error) {
	if cfg.Auth.Token != "" || cfg.HostAccess != nil || cfg.TrustCallerAuthentication ||
		cfg.Auth.Proxy.TrustedActorHeader != "" || !httpd.OwnerLocalTransport(ctx) {
		return "", nil
	}
	binding, err := cfg.DB.FederationBindingByProject(ctx, projectID)
	if errors.Is(err, db.ErrNotFound) {
		return httpd.WebLocalActor, nil
	}
	if err != nil {
		return "", httpd.InternalAPIError(err)
	}
	if binding.Enabled {
		return "", nil
	}
	return httpd.WebLocalActor, nil
}
