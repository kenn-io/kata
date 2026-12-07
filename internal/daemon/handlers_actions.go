package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shortid"
	"go.kenn.io/kata/internal/transcript"
)

// registerActionsHandlers installs POST /actions/close and /actions/reopen.
// CloseIssue and ReopenIssue return changed=false with a nil event when the
// issue is already in the target state; both fields propagate verbatim into
// the MutationResponse envelope.
func registerActionsHandlers(humaAPI huma.API, cfg ServerConfig) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "closeIssue",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/actions/close",
	}, withParentReady(cfg, func(ctx context.Context, in *api.CloseActionRequest) (*api.MutationResponse, error) {
		if (in.IdempotencyKey != "" || in.IfMatch != "") &&
			in.Body.RetryProtocol != api.CloseRetryProtocol {
			return nil, api.NewError(400, "retry_protocol_required",
				"retry_protocol close-v1 is required with close retry headers", "", nil)
		}
		actor, err := attributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		if in.Body.Transcript != nil {
			if err := in.Body.Transcript.Validate(); err != nil {
				return nil, api.NewError(400, "validation", err.Error(), "", nil)
			}
		}
		if selection := in.Body.TranscriptSelection; selection != nil {
			if (in.Body.Transcript == nil && selection.Record) || (selection.ProjectID == 0 && in.Body.Transcript != nil && in.Body.Transcript.URL != "") {
				return nil, api.NewError(400, "validation", "a recorded transcript selection requires a candidate and an unknown project requires an empty URL", "", nil)
			}
		}
		// Owner-local TUI closes bypass substance / evidence validation:
		// the interactive human path is "press x to close" and a 40-char
		// rationale prompt would just annoy the user. Forwarded and
		// non-loopback TCP callers cannot assert this exception through
		// the request body.
		// Structural guards (parent-close, throttle, repeated-message)
		// still apply, so the audit trail still gates lazy parent-closes
		// and reviewers can spot the no-evidence rows.
		//
		// Reason defaulting is handled here, at the handler boundary,
		// so the db layer never silently coerces an empty reason. The
		// TUI client always sends "done"; the explicit fallback below
		// covers older clients and keeps the policy visible.
		if in.Body.Source == "tui" && in.Body.Reason == "" {
			in.Body.Reason = "done"
		}
		ifMatchRev, err := parseOptionalIfMatchRevision(in.IfMatch)
		if err != nil {
			return nil, err
		}
		// The TUI bypass is scoped to reason="done" — the only shape
		// the interactive "press x to close" path ever produces. A
		// caller sending source="tui" with reason="duplicate" or
		// reason="superseded" is either a misconfigured client or an
		// agent trying to route around the evidence-target check by
		// claiming a TUI origin; require full validation in that case
		// so duplicate/superseded closes still must carry their typed
		// targets and won't corrupt the audit trail.
		tuiBypass := tuiBypassAllowed(ctx, in.Body.Source, in.Body.Reason)
		var actorSubject string
		if principal, ok := PrincipalFromContext(ctx); ok && principal.Kind == PrincipalHost {
			actorSubject = principal.Subject
		}
		idempotencyFingerprint := ""
		includeDeleted := db.IncludeDeletedNo
		if in.IdempotencyKey != "" {
			// Receipts remain replayable after a soft delete.
			includeDeleted = db.IncludeDeletedYes
		}
		issue, err := activeIssueByRef(ctx, cfg.DB, in.ProjectID, in.Ref, includeDeleted)
		if err != nil {
			return nil, err
		}
		if in.IdempotencyKey != "" {
			// A close key keeps one lock across project moves and still
			// serializes project-key collisions with another issue. Receipt
			// lookup below remains scoped to the resolved issue and project.
			release, err := cfg.DB.AcquireIdempotencyLock(ctx, 0, "issue.closed\x00"+in.IdempotencyKey)
			if err != nil {
				return nil, internalAPIError(err)
			}
			defer func() { _ = release() }()
			match, err := lookupCloseIdempotencyMatchForIssue(ctx, cfg, issue, in.IdempotencyKey)
			if err != nil {
				return nil, err
			}
			if match != nil {
				idempotencyFingerprint = closeIdempotencyFingerprint(
					issue.UID, in.Ref, actor, in.Body.Reason, in.Body.Message, in.Body.Source,
					in.Body.Evidence, in.Body.DryRun, ifMatchRev, in.Body.Transcript, in.Body.Overrule)
				return closeIdempotencyResponse(ctx, cfg, match, idempotencyFingerprint)
			}
		}
		if issue.DeletedAt != nil {
			return nil, api.NewError(404, "issue_not_found", "issue not found", "", nil)
		}
		if in.IdempotencyKey != "" {
			idempotencyFingerprint = closeIdempotencyFingerprint(
				issue.UID, in.Ref, actor, in.Body.Reason, in.Body.Message, in.Body.Source,
				in.Body.Evidence, in.Body.DryRun, ifMatchRev, in.Body.Transcript, in.Body.Overrule)
		}
		if selection := in.Body.TranscriptSelection; selection != nil && selection.ProjectID > 0 && selection.ProjectID != issue.ProjectID {
			return nil, api.NewError(409, "issue_moved", "issue moved to another project before the close", "resolve the issue in its current project and retry", nil)
		}
		if ifMatchRev != nil && issue.Revision != *ifMatchRev {
			return nil, api.NewError(412, "revision_conflict",
				fmt.Sprintf("issue revision is %d", issue.Revision), "", nil)
		}
		// Already-closed short-circuit. CloseIssue itself returns
		// changed=false for this case; short-circuiting before the
		// guards (and substance / evidence validation) keeps idempotent
		// retries from failing with 400 / 409 / 429 when the retry
		// happens to omit fields the validator requires, when a child
		// has landed since the original close, or when the throttle
		// window is hot. Validation only gates real state transitions.
		if issue.Status == "closed" {
			if in.IdempotencyKey != "" {
				return nil, api.NewError(409, "issue_already_closed",
					"issue was already closed by another request",
					"omit --idempotency-key to accept the current state", nil)
			}
			out := &api.MutationResponse{}
			out.Body.Issue = issue
			return out, nil
		}
		if err := requireFederatedIssueClaim(ctx, cfg, in.ProjectID, issue, actor); err != nil {
			return nil, err
		}
		if !tuiBypass {
			if err := ValidateCloseInput(in.Body.Reason, in.Body.Message, in.Body.Evidence); err != nil {
				return nil, closeRefusalHint(ctx, cfg.DB, issue, in.Body, ifMatchRev, api.NewError(400, "validation", err.Error(), "", nil))
			}
		}
		// Every close stores resolved target UIDs, so later moves cannot change
		// which issue the evidence names.
		dbEvidence, err := resolveEvidenceTargets(ctx, cfg.DB, in.ProjectID, issue, in.Body.Evidence)
		if err != nil {
			return nil, closeRefusalHint(ctx, cfg.DB, issue, in.Body, ifMatchRev, api.NewError(400, "validation", err.Error(), "", nil))
		}
		var verificationIssues []string
		warnings, overruled, err := checkCloseVerification(ctx, cfg, issue, in.Body, dbEvidence, &verificationIssues)
		if err != nil {
			return nil, closeRefusalHint(ctx, cfg.DB, issue, in.Body, ifMatchRev, err)
		}
		if err := CheckParentCloseCompleteness(ctx, cfg.DB, issue.ID, issue.ShortID, issue.ProjectID); err != nil {
			return nil, api.NewError(409, "parent_has_open_children",
				scopedCloseRefusal(ctx, err.Error(), "issue has open children; close them before closing the parent"), "", nil)
		}
		now := time.Now()
		if _, err := db.ResolveAttachmentEvidence(issue, dbEvidence); err != nil {
			return nil, api.NewError(400, "validation", err.Error(), "", nil)
		}
		// Burst/prose throttles are opt-in via [close.throttle] enabled=true
		// for operators who want stricter pacing.
		if cfg.CloseThrottle.SiblingBurstEnabled {
			if parentRef, cohort, refusal := CheckSiblingCloseThrottle(
				ctx, cfg.DB, issue, actor, now, cfg.CloseThrottle.SiblingBurstWindow); refusal != nil {
				// Dry-run is side-effect-free: surface the 429 but skip persisting
				// an audit event so kata events --tail doesn't fill with would-be
				// refusals from validation probes.
				if !in.Body.DryRun {
					if err := emitThrottledEvent(ctx, cfg, issue, actor,
						db.CloseThrottledPayload{
							Reason: db.CloseThrottleReasonSiblingBurst,
							Parent: parentRef,
							Cohort: cohort,
						}); err != nil {
						return nil, internalAPIError(err)
					}
				}
				return nil, api.NewError(429, "sibling_throttle",
					scopedCloseRefusal(ctx, refusal.Error(), "close temporarily refused by sibling completion policy"), "", nil)
			}
			if priorRef, parentRef, refusal := CheckRepeatedMessageGuard(
				ctx, cfg.DB, issue,
				actor, in.Body.Reason, in.Body.Message, now); refusal != nil {
				if !in.Body.DryRun {
					if err := emitThrottledEvent(ctx, cfg, issue, actor,
						db.CloseThrottledPayload{
							Reason: db.CloseThrottleReasonDuplicateMessage,
							Parent: parentRef,
							Prior:  &priorRef,
						}); err != nil {
						return nil, internalAPIError(err)
					}
				}
				return nil, api.NewError(429, "duplicate_message",
					scopedCloseRefusal(ctx, refusal.Error(), "close temporarily refused by repeated-message policy"), "", nil)
			}
		}
		if err := captureFileEvidence(ctx, cfg, dbEvidence); err != nil {
			return nil, api.NewError(400, "file_evidence_unavailable", err.Error(), "", nil)
		}
		// Dry-run: report what would happen after all guards run, but
		// skip the DB mutation. Validation, evidence-target resolution,
		// parent completeness, sibling-throttle, and repeated-message
		// guards all run first so their refusals surface in dry-run
		// output too.
		if in.Body.DryRun {
			out := &api.MutationResponse{}
			out.Body.Issue = issue
			raw, err := json.Marshal(map[string]any{"verification_warnings": warnings})
			if err != nil {
				return nil, internalAPIError(err)
			}
			preview, err := projectCloseEvent(ctx, cfg.DB, &db.Event{Type: "issue.closed", IssueUID: &issue.UID, ProjectUID: issue.ProjectUID, Payload: string(raw)})
			if err != nil {
				return nil, internalAPIError(err)
			}
			out.Body.Warnings = projectedCloseWarnings(preview)
			out.Body.VerificationEndpointProjects = projectedCloseEndpointProjects(preview)
			return out, nil
		}
		recordedTranscript := in.Body.Transcript
		if selection := in.Body.TranscriptSelection; selection != nil && !selection.Record {
			recordedTranscript = nil
		}
		var updated db.Issue
		var evt *db.Event
		var events []db.Event
		var changed bool
		err = cfg.DB.RetryTransient(ctx, func() error {
			var err error
			evt = nil
			events = nil
			updated, events, changed, err = cfg.DB.CloseIssueGuarded(ctx, db.CloseIssueParams{
				IssueID: issue.ID, ExpectedProjectID: issue.ProjectID,
				Reason: in.Body.Reason, Actor: actor, ActorSubject: actorSubject,
				Message: in.Body.Message, Evidence: dbEvidence, IfMatchRev: ifMatchRev,
				VerificationWarnings: warnings, OverruledRefutations: overruled, VerificationIssueUIDs: verificationIssues,
				Transcript:     recordedTranscript,
				IdempotencyKey: in.IdempotencyKey, IdempotencyFingerprint: idempotencyFingerprint,
				DisallowRecurrenceEffects: issueScopeFromContext(ctx) != nil,
			})
			if len(events) > 0 {
				evt = &events[0]
			}
			return err
		})
		if err == nil && changed {
			cfg.Publish().EventsByProject(events)
			captureCoreAction(ctx, cfg, "issue_closed", in.Surface)
		}
		if err != nil {
			// A connection can fail after the database commits. The keyed
			// receipt proves whether this attempt landed. When it did, the
			// batch this attempt returned is the committed batch, so publish
			// it exactly once before replying with the receipt.
			if in.IdempotencyKey != "" {
				match, lookupErr := lookupCloseIdempotencyMatchForIssue(
					ctx, cfg, issue, in.IdempotencyKey)
				if lookupErr != nil {
					return nil, lookupErr
				}
				if match != nil {
					if len(events) > 0 && events[0].UID == match.Event.UID {
						cfg.Publish().EventsByProject(events)
						captureCoreAction(ctx, cfg, "issue_closed", in.Surface)
					}
					return closeIdempotencyResponse(ctx, cfg, match, idempotencyFingerprint)
				}
			}
			if errors.Is(err, db.ErrAttachmentEvidence) {
				return nil, api.NewError(400, "validation", err.Error(), "", nil)
			}
			if revisionConflict, ok := errors.AsType[*db.RevisionConflictError](err); ok {
				return nil, api.NewError(412, "revision_conflict",
					fmt.Sprintf("issue revision is %d", revisionConflict.CurrentRevision), "", nil)
			}
			// In-transaction guard re-fires when a concurrent link/create
			// added an open child between the read-side guard and the
			// close write. Map it to the same 409 code so clients see
			// one consistent error shape; recompute the listing for the
			// friendlier message.
			if errors.Is(err, db.ErrOpenChildren) {
				detail := err.Error()
				if listErr := CheckParentCloseCompleteness(ctx, cfg.DB,
					issue.ID, issue.ShortID, issue.ProjectID); listErr != nil {
					detail = listErr.Error()
				}
				return nil, api.NewError(409, "parent_has_open_children",
					scopedCloseRefusal(ctx, detail, "issue has open children; close them before closing the parent"), "", nil)
			}
			if errors.Is(err, db.ErrIssueProjectChanged) {
				return nil, api.NewError(409, "issue_moved",
					"issue moved to another project before the close committed",
					"resolve the issue in its current project and retry", nil)
			}
			if errors.Is(err, db.ErrRecurrenceEffectsForbidden) {
				return nil, api.NewError(409, "scoped_effect_forbidden",
					"operation would affect resources outside the credential scope", "", nil)
			}
			if errors.Is(err, db.ErrFederatedReadOnly) {
				return nil, federationReadOnlyError(err)
			}
			if errors.Is(err, db.ErrEvidenceTargetUnavailable) {
				return nil, api.NewError(400, "validation", "evidence target issue was deleted before the close committed", "", nil)
			}
			return nil, internalAPIError(err)
		}
		// A database retry can observe that its first attempt committed even
		// when the commit response was lost. Recover that attempt's receipt
		// before returning a plain no-op response.
		if !changed && in.IdempotencyKey != "" {
			reuse, err := tryCloseIdempotencyMatch(
				ctx, cfg, issue, in.IdempotencyKey, idempotencyFingerprint)
			if err != nil {
				return nil, err
			}
			if reuse != nil {
				return reuse, nil
			}
			return nil, api.NewError(409, "issue_already_closed",
				"issue was closed by another request before this close committed",
				"retry after reopening, or omit --idempotency-key to accept the current state", nil)
		}
		evt, err = scopedMutationEvent(ctx, cfg.DB, evt)
		if err != nil {
			return nil, err
		}
		out := &api.MutationResponse{}
		out.Body.Issue = updated
		out.Body.Event = evt
		out.Body.Changed = changed
		out.Body.Warnings = projectedCloseWarnings(evt)
		return out, nil
	}))

	huma.Register(humaAPI, huma.Operation{
		OperationID: "reopenIssue",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/actions/reopen",
	}, func(ctx context.Context, in *api.ActionRequest) (*api.MutationResponse, error) {
		actor, err := attributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		ifMatchRev, err := parseOptionalIfMatchRevision(in.IfMatch)
		if err != nil {
			return nil, err
		}
		issue, err := activeIssueByRef(ctx, cfg.DB, in.ProjectID, in.Ref, db.IncludeDeletedNo)
		if err != nil {
			return nil, err
		}
		if ifMatchRev != nil && issue.Revision != *ifMatchRev {
			return nil, issueRevisionConflictError(issue.Revision)
		}
		if issue.Status == "open" {
			out := &api.MutationResponse{}
			out.Body.Issue = issue
			return out, nil
		}
		if err := requireFederatedIssueClaim(ctx, cfg, in.ProjectID, issue, actor); err != nil {
			return nil, err
		}
		var updated db.Issue
		var evt *db.Event
		var changed bool
		err = cfg.DB.RetryTransient(ctx, func() error {
			var err error
			updated, evt, changed, err = cfg.DB.ReopenIssueGuarded(ctx, db.ReopenIssueParams{
				IssueID: issue.ID, Actor: actor, IfMatchRev: ifMatchRev,
			})
			return err
		})
		if err != nil {
			if conflict, ok := errors.AsType[*db.RevisionConflictError](err); ok {
				return nil, issueRevisionConflictError(conflict.CurrentRevision)
			}
			if apiErr := federationReadOnlyError(err); apiErr != nil {
				return nil, apiErr
			}
			return nil, internalAPIError(err)
		}
		if changed && evt != nil {
			cfg.Publish().Event(evt.ProjectID, *evt)
		}
		evt, err = scopedMutationEvent(ctx, cfg.DB, evt)
		if err != nil {
			return nil, err
		}
		out := &api.MutationResponse{}
		out.Body.Issue = updated
		out.Body.Event = evt
		out.Body.Changed = changed
		return out, nil
	})
}

func withParentReady(cfg ServerConfig, handler func(context.Context, *api.CloseActionRequest) (*api.MutationResponse, error)) func(context.Context, *api.CloseActionRequest) (*api.MutationResponse, error) {
	return func(ctx context.Context, in *api.CloseActionRequest) (*api.MutationResponse, error) {
		out, err := handler(ctx, in)
		if err != nil || out == nil || !out.Body.Changed || out.Body.Event == nil || out.Body.Event.ReadyParentID == 0 {
			return out, err
		}
		if parent, err := loadParentByID(ctx, cfg.DB, out.Body.Event.ReadyParentID); err == nil {
			out.Body.ParentReady = parent
		}
		return out, nil
	}
}

func tryCloseIdempotencyMatch(
	ctx context.Context,
	cfg ServerConfig,
	issue db.Issue,
	key, fingerprint string,
) (*api.MutationResponse, error) {
	match, err := lookupCloseIdempotencyMatchForIssue(ctx, cfg, issue, key)
	if err != nil {
		return nil, err
	}
	if match == nil {
		return nil, nil
	}
	return closeIdempotencyResponse(ctx, cfg, match, fingerprint)
}

// lookupCloseIdempotencyMatchForIssue prioritizes this issue's stable receipt,
// even when a later move left it in an intermediate project. New keys still
// check the current project for collisions with another issue's close.
func lookupCloseIdempotencyMatchForIssue(
	ctx context.Context, cfg ServerConfig, issue db.Issue, key string,
) (*db.IdempotencyMatch, error) {
	match, err := cfg.DB.LookupIssueMutationIdempotencyByIssue(
		ctx, issue.UID, "issue.closed", key, time.Now().Add(-idempotencyWindow))
	if err != nil {
		return nil, internalAPIError(err)
	}
	if match != nil {
		return match, nil
	}
	return lookupCloseIdempotencyMatch(ctx, cfg, issue.ProjectID, key)
}

func lookupCloseIdempotencyMatch(
	ctx context.Context, cfg ServerConfig, projectID int64, key string,
) (*db.IdempotencyMatch, error) {
	match, err := cfg.DB.LookupIssueMutationIdempotency(
		ctx, projectID, "issue.closed", key, time.Now().Add(-idempotencyWindow))
	if err != nil {
		return nil, internalAPIError(err)
	}
	return match, nil
}

func closeIdempotencyResponse(
	ctx context.Context, cfg ServerConfig, match *db.IdempotencyMatch, fingerprint string,
) (*api.MutationResponse, error) {
	current, err := cfg.DB.IssueByID(ctx, match.IssueID)
	if err != nil {
		return nil, internalAPIError(err)
	}
	// The issue may have moved since the original close. Replaying the
	// receipt exposes its current state, so the project it lives in now must
	// be active and inside the caller's host scope.
	if _, err := activeProjectByID(ctx, cfg.DB, current.ProjectID); err != nil {
		return nil, err
	}
	if _, err := authorizeHostProjectScope(ctx, []int64{current.ProjectID}, nil, false); err != nil {
		return nil, err
	}
	if err := authorizeIssueScopedIssue(ctx, cfg.DB, current); err != nil {
		return nil, err
	}
	if match.Fingerprint != fingerprint || !closeReceiptSubjectMatches(ctx, match.Event.Payload) {
		return nil, api.NewError(409, "idempotency_mismatch",
			"idempotency key matched a prior close with a different fingerprint",
			"use a fresh key or send the exact original close request", nil)
	}
	original, err := scopedMutationEvent(ctx, cfg.DB, &match.Event)
	if err != nil {
		return nil, err
	}
	// A receipt found by issue UID can predate a move. Its event stays in the
	// former project, which this request may not be allowed to see.
	if original != nil && !db.ProjectAttributionVisible(ctx, original.ProjectUID) {
		original = nil
	}
	out := &api.MutationResponse{}
	out.Body.Issue = current
	out.Body.OriginalEvent = original
	out.Body.Reused = true
	out.Body.Warnings = projectedCloseWarnings(original)
	return out, nil
}

func closeReceiptSubjectMatches(ctx context.Context, payload string) bool {
	var event struct {
		ActorSubject string `json:"actor_subject"`
	}
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		return false
	}
	principal, ok := PrincipalFromContext(ctx)
	return event.ActorSubject == "" || (ok && principal.Kind == PrincipalHost && principal.Subject == event.ActorSubject)
}

func scopedCloseRefusal(ctx context.Context, unrestricted, scoped string) string {
	_, restricted := db.AuthorizedProjects(ctx)
	if restricted || issueScopeFromContext(ctx) != nil {
		return scoped
	}
	return unrestricted
}

func scopedMutationEvent(
	ctx context.Context, store db.Storage, event *db.Event,
) (*db.Event, error) {
	scope := issueScopeFromContext(ctx)
	if event == nil {
		return event, nil
	}
	if scope == nil {
		if _, restricted := db.AuthorizedProjects(ctx); !restricted {
			return projectCloseEvent(ctx, store, event)
		}
		return projectScopedMutationEvent(ctx, store, event)
	}
	allowed, _, err := issueScopedAllowedIDSet(ctx, store)
	if err != nil {
		return nil, err
	}
	projectedEvents, visibleEvents, err := projectIssueScopedEvents(ctx, store, []db.Event{*event}, allowed, scope.ProjectUID)
	if err != nil {
		return nil, internalAPIError(err)
	}
	if !visibleEvents[0] {
		return nil, nil
	}
	return &projectedEvents[0], nil
}

// projectScopedMutationEvent applies the event-read reference boundary to
// mutation receipts. A receipt may refer to issues that are no longer inside
// the caller's authorized project scope, even when its subject issue remains
// accessible.
func projectScopedMutationEvent(
	ctx context.Context, store db.Storage, event *db.Event,
) (*db.Event, error) {
	lookup := newProjectScopeEventIssueLookup(ctx, store)
	reset, err := db.EventRequiresProjectScopeReset(ctx, *event, lookup.IssueByUID, lookup.IssueByRef, lookup.CommentIssueByUID)
	if err != nil {
		return nil, err
	}
	if reset {
		return nil, nil
	}
	return projectCloseEvent(ctx, store, event)
}

func newProjectScopeEventIssueLookup(ctx context.Context, store db.Storage) *db.EventIssueLookup {
	return db.NewEventIssueLookup(
		func(uid string) (db.Issue, error) {
			return store.IssueByUID(ctx, uid, db.IncludeDeletedYes)
		},
		func(projectUID, ref string) (db.Issue, error) {
			parsed, err := shortid.Parse(ref)
			if err != nil {
				return db.Issue{}, db.ErrNotFound
			}
			if parsed.ULID != "" {
				return store.IssueByUID(ctx, parsed.ULID, db.IncludeDeletedYes)
			}

			var project db.Project
			if parsed.Project != "" {
				project, err = store.ProjectByNameIncludingArchived(ctx, parsed.Project)
			} else {
				project, err = store.ProjectByUID(ctx, projectUID)
			}
			if err != nil {
				return db.Issue{}, err
			}
			issue, err := store.IssueByShortID(ctx, project.ID, parsed.ShortID, db.IncludeDeletedYes)
			if err != nil {
				return db.Issue{}, err
			}
			// Event projection uses direct reference lookup. IssueByShortID can
			// follow historical moved aliases, so reject a result that is not the
			// current row for this exact project-local reference.
			if issue.ProjectID != project.ID || issue.ShortID != parsed.ShortID {
				return db.Issue{}, db.ErrNotFound
			}
			return issue, nil
		},
		func(uid string) (db.Issue, error) {
			owners, err := store.CommentIssueIDsByUIDs(ctx, []string{uid})
			if err != nil {
				return db.Issue{}, err
			}
			id, found := owners[uid]
			if !found {
				return db.Issue{}, db.ErrNotFound
			}
			return store.IssueByID(ctx, id)
		},
	)
}

// scopedMutationEvents is the multi-event form of scopedMutationEvent for
// responses that carry an ordered batch (e.g. the atomic edit response).
// The second return reports whether the caller is issue-scoped: unscoped
// callers get their slice back untouched so raw responses never change.
func scopedMutationEvents(
	ctx context.Context, store db.Storage, events []db.Event,
) ([]db.Event, bool, error) {
	scope := issueScopeFromContext(ctx)
	if scope == nil || len(events) == 0 {
		return events, false, nil
	}
	allowed, _, err := issueScopedAllowedIDSet(ctx, store)
	if err != nil {
		return nil, true, err
	}
	projected, visible, err := projectIssueScopedEvents(ctx, store, events, allowed, scope.ProjectUID)
	if err != nil {
		return nil, true, internalAPIError(err)
	}
	projectedEvents := make([]db.Event, 0, len(events))
	for index := range events {
		if !visible[index] {
			continue
		}
		projectedEvents = append(projectedEvents, projected[index])
	}
	return projectedEvents, true, nil
}

func closeIdempotencyFingerprint(
	issueUID, requestRef, actor, reason, message, source string,
	evidence []api.Evidence,
	dryRun bool,
	ifMatchRev *int64,
	ref *transcript.Transcript,
	overrules ...[]string,
) string {
	// The session identifies the request; its URL is a derived locator, so a
	// changed AgentsView base still replays the original close.
	var session *transcript.Transcript
	if ref != nil {
		session = &transcript.Transcript{Agent: ref.Agent, SessionID: ref.SessionID}
	}
	var overrule []string
	if len(overrules) > 0 {
		overrule = overrules[0]
	}
	encoded, _ := json.Marshal(struct {
		Overrule   []string               `json:"overrule,omitempty"`
		IssueUID   string                 `json:"issue_uid"`
		RequestRef string                 `json:"request_ref"`
		Actor      string                 `json:"actor"`
		Reason     string                 `json:"reason"`
		Message    string                 `json:"message"`
		Source     string                 `json:"source"`
		Evidence   []api.Evidence         `json:"evidence"`
		DryRun     bool                   `json:"dry_run"`
		IfMatchRev *int64                 `json:"if_match_revision"`
		Transcript *transcript.Transcript `json:"transcript,omitempty"`
	}{
		Overrule: overrule,
		IssueUID: issueUID, RequestRef: requestRef,
		Actor: actor, Reason: reason, Message: message,
		Source: source, Evidence: evidence, DryRun: dryRun, IfMatchRev: ifMatchRev,
		Transcript: session,
	})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// resolveEvidenceTargets resolves duplicate-of and superseded-by issue
// refs in the same project and rejects targets that are missing or that
// point at the issue being closed. ValidateCloseInput already checks that
// the issue ref is non-empty; this is the database-backed half of the
// check that the pure-function validator (used by unit tests) intentionally
// omits.
//
// Errors are plain so the caller can wrap them in the 400 validation
// envelope alongside the other shape-check errors.
func resolveEvidenceTargets(
	ctx context.Context, store db.Storage,
	projectID int64, closing db.Issue, evidence []api.Evidence,
) ([]db.Evidence, error) {
	resolved := evidenceToDB(evidence)
	for i, e := range evidence {
		switch e.Type {
		case api.EvidenceDuplicateOf, api.EvidenceSupersededBy:
		default:
			continue
		}
		// closeIssue requires complete AllProjects host authority before
		// dispatch, including targets reached through historical references.
		// The issue/token boundary still needs the per-issue check below.
		target, err := resolveIssueRef(ctx, store, projectID, e.IssueRef, db.IncludeDeletedNo)
		if err != nil {
			return nil, fmt.Errorf("evidence[%d] %s target %q does not exist in this project",
				i, e.Type, e.IssueRef)
		}
		if err := authorizeIssueScopedIssue(ctx, store, target); err != nil {
			return nil, fmt.Errorf("evidence[%d] %s target %q does not exist in this project",
				i, e.Type, e.IssueRef)
		}
		if target.ID == closing.ID {
			return nil, fmt.Errorf("evidence[%d] %s cannot reference the issue being closed (%s)",
				i, e.Type, closing.ShortID)
		}
		// The event belongs to the issue's current project. Retain the target
		// identity resolved in the request project, independent of later moves.
		resolved[i].IssueRef = target.UID
	}
	return resolved, nil
}

// evidenceToDB performs the 1:1 conversion from the api wire type to the
// db storage type, mirroring the pattern used for LinkChanges /
// AtomicEditChanges. The db package can't import api directly because
// internal/api already imports internal/db; both types remain
// field-for-field identical and the daemon handles the boundary.
func evidenceToDB(in []api.Evidence) []db.Evidence {
	out := make([]db.Evidence, len(in))
	for i, e := range in {
		out[i] = db.Evidence{
			File:         e.File,
			Type:         string(e.Type),
			Comment:      e.Comment,
			SHA:          e.SHA,
			URL:          e.URL,
			Command:      e.Command,
			Paths:        e.Paths,
			Account:      e.Account,
			Rationale:    e.Rationale,
			IssueRef:     e.IssueRef,
			AttachmentID: e.AttachmentID,
		}
	}
	return out
}
