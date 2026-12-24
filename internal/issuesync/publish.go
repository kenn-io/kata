package issuesync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// PublishAdapter is optional; read-only sync adapters need not publish.
type PublishAdapter interface {
	OpenPublish(context.Context, db.IssueSyncBinding) (PublishSession, error)
}

// PublishSession talks to one bound source for one publication.
type PublishSession interface {
	// Create validates the issue's title and body and the destination, then
	// sends one create. It must call admit immediately before that single
	// mutation, after any pacing, and must never retry it. A returned
	// ExternalID is a confirmed identity even when the error is non-nil.
	Create(ctx context.Context, issue db.Issue, admit func(context.Context) error) (db.IssuePublicationRemote, error)
	// ReadCreated verifies an existing object in the bound source and never
	// creates one. The identity is an operator's ID for adoption, or the saved
	// identity and locator for resumption (GitHub needs its issue number).
	ReadCreated(context.Context, db.IssuePublicationRemote) (db.IssuePublicationRemote, error)
}

// PublisherConfig supplies storage, provider access, and event delivery.
type PublisherConfig struct {
	Store     db.Storage
	Adapter   PublishAdapter
	Clock     func() time.Time
	EventSink func(context.Context, int64, []db.Event) error
}

// Publisher coordinates one foreground create or explicit recovery operation.
type Publisher struct{ config PublisherConfig }

// PublishRequest selects the native issue, actor, and optional recovery action.
type PublishRequest struct {
	Link                                        bool
	ProjectID, IssueID                          int64
	Provider, Actor, Adopt, AttemptUID, Message string
	ResolveNotCreated                           bool
}

// PublishResult returns the verified source mapping and operation outcome.
type PublishResult struct {
	Provider   string `json:"provider"`
	IssueUID   string `json:"issue_uid"`
	IssueRef   string `json:"issue_ref"`
	SourceKey  string `json:"source_key"`
	ExternalID string `json:"external_id,omitempty"`
	URL        string `json:"url,omitempty"`
	Result     string `json:"result"`
}

// PublishError deliberately excludes provider diagnostics and issue content.
type PublishError struct {
	Code, Provider string
	Pending        *db.IssuePublicationPendingError
}

func (e *PublishError) Error() string {
	if e.Pending != nil {
		return e.Code + ": " + e.Pending.Error()
	}
	if message, hint, ok := e.ValidationDetails(); ok {
		return e.Code + ": " + message + " " + hint
	}
	return e.Code
}
func (e *PublishError) Unwrap() error {
	if e.Pending == nil {
		return nil
	}
	return e.Pending
}

// publishRunTimeout ends a publication before its sync claim can go stale.
const publishRunTimeout = DefaultStaleLockTTL - 5*time.Minute

// NewPublisher constructs a coordinator for one bound source.
func NewPublisher(c PublisherConfig) *Publisher {
	if c.Clock == nil {
		c.Clock = time.Now
	}
	return &Publisher{config: c}
}

// publishRun is the state of one Publish call after it claimed the issue.
type publishRun struct {
	*Publisher
	store   db.IssuePublicationStore
	request PublishRequest
	claim   db.IssuePublicationClaim
	// keepClaim leaves the sync claim to go stale after an uncertain create, so
	// an in-flight request can finish before recovery or ordinary sync runs.
	keepClaim bool
}

// failure names the unfinished attempt, if any, so the caller can recover it.
func (r *publishRun) failure(ctx context.Context, code string, pending *db.IssuePublication) error {
	e := &PublishError{Code: code, Provider: r.request.Provider}
	if pending != nil {
		issue := r.claim.Issue
		ref := issue.UID
		if project, err := r.config.Store.ProjectByID(ctx, issue.ProjectID); err == nil && project.Name != "" && issue.ShortID != "" {
			ref = project.Name + "#" + issue.ShortID
		}
		e.Pending = &db.IssuePublicationPendingError{AttemptUID: pending.AttemptUID, Provider: pending.Provider, IssueUID: pending.IssueUID, IssueRef: ref, Phase: pending.Phase}
	}
	return e
}

func (r *publishRun) open(ctx context.Context, pending *db.IssuePublication) (PublishSession, error) {
	session, err := r.config.Adapter.OpenPublish(ctx, r.claim.Binding)
	if err != nil || session == nil {
		return nil, r.failure(ctx, publicationValidationCode(err, "publication_source_unavailable"), pending)
	}
	return session, nil
}

func (r *publishRun) read(ctx context.Context, identity db.IssuePublicationRemote, pending *db.IssuePublication) (db.IssuePublicationRemote, error) {
	session, err := r.open(ctx, pending)
	if err != nil {
		return db.IssuePublicationRemote{}, err
	}
	remote, err := session.ReadCreated(ctx, identity)
	if err != nil {
		return remote, r.failure(ctx, publicationValidationCode(err, r.readFailureCode()), pending)
	}
	return remote, nil
}

// readFailureCode keeps publication wording out of link errors.
func (r *publishRun) readFailureCode() string {
	if r.request.Link {
		return "remote_read_failed"
	}
	return "publication_recovery_read_failed"
}

// cleanup bounds a write that must finish even though the caller went away.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), runnerCleanupTimeout)
}

// Publish is an explicit foreground operation. A saved attempt is only read
// or attached; it never authorizes another create.
func (p *Publisher) Publish(ctx context.Context, request PublishRequest) (PublishResult, error) {
	var zero PublishResult
	r := &publishRun{Publisher: p, request: request}
	if strings.TrimSpace(request.Actor) == "" || request.Provider == "" || request.ProjectID <= 0 || request.IssueID <= 0 ||
		(request.Link && strings.TrimSpace(request.Adopt) == "") || (request.Adopt != "" && request.ResolveNotCreated) ||
		(request.ResolveNotCreated && (request.AttemptUID == "" || strings.TrimSpace(request.Message) == "")) ||
		(!request.ResolveNotCreated && (request.AttemptUID != "" || request.Message != "")) {
		return zero, &PublishError{Code: "invalid_publish_request", Provider: request.Provider}
	}
	var ok bool
	if r.store, ok = p.config.Store.(db.IssuePublicationStore); !ok || p.config.Adapter == nil {
		return zero, &PublishError{Code: "publishing_unavailable", Provider: request.Provider}
	}
	ctx, cancel := context.WithTimeout(ctx, publishRunTimeout)
	defer cancel()
	now := p.config.Clock().UTC().Truncate(time.Millisecond)
	var err error
	r.claim, err = r.store.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{
		ProjectID: request.ProjectID, IssueID: request.IssueID, Provider: request.Provider,
		Now: now, StaleBefore: now.Add(-DefaultStaleLockTTL), Link: request.Link, Recovery: request.Adopt != "" || request.ResolveNotCreated,
	})
	if err != nil {
		return zero, err
	}
	issue, pending := r.claim.Issue, r.claim.Pending
	result := PublishResult{Provider: request.Provider, IssueUID: issue.UID, IssueRef: issue.ShortID, SourceKey: r.claim.Binding.SourceKey}
	if mapping := r.claim.Mapping; mapping != nil {
		if request.ResolveNotCreated {
			return zero, r.failure(ctx, "publication_attempt_mismatch", nil)
		}
		if request.Adopt != "" {
			remote, err := r.read(ctx, db.IssuePublicationRemote{ExternalID: request.Adopt}, nil)
			if err != nil {
				return zero, err
			}
			if remote.ExternalID != mapping.ExternalID {
				if request.Link {
					return zero, fmt.Errorf("%w: %s is already linked to another %s task (%s)", db.ErrImportValidation, r.claim.Issue.ShortID, db.IssueSyncLabel(request.Provider), mapping.ExternalID)
				}
				return zero, r.failure(ctx, "publication_adoption_mismatch", nil)
			}
		}
		result.ExternalID, result.Result = mapping.ExternalID, "already_published"
		if request.Link {
			result.Result = "already_linked"
		}
		return result, nil
	}
	defer func() {
		if r.keepClaim {
			return
		}
		cleanup, done := cleanupContext(ctx)
		defer done()
		_ = r.store.ReleaseIssuePublication(cleanup, r.claim.Guard)
	}()
	var remote db.IssuePublicationRemote
	switch {
	case request.ResolveNotCreated:
		if pending == nil || pending.AttemptUID != request.AttemptUID {
			return zero, r.failure(ctx, "publication_attempt_mismatch", pending)
		}
		// This audited attestation clears the attempt in any phase, even with a
		// retained identity. A wrong attestation lets the next publish duplicate.
		events, err := r.store.ResolveIssuePublication(ctx, db.IssuePublicationResolve{Guard: r.claim.Guard, AttemptUID: request.AttemptUID, Actor: request.Actor, Message: request.Message})
		if err != nil {
			return zero, err
		}
		result.Result = "resolved_not_created"
		return result, p.deliver(ctx, request.ProjectID, events)
	case request.Adopt != "":
		if !request.Link && pending == nil && r.claim.Binding.Enabled {
			return zero, r.failure(ctx, "restore_adoption_requires_disabled_binding", nil)
		}
		// The operator's ID is provider-native and may differ from a saved
		// canonical ID; attachment checks that both name the same object.
		if remote, err = r.read(ctx, db.IssuePublicationRemote{ExternalID: request.Adopt}, pending); err != nil {
			return zero, err
		}
		result.Result = "recovered"
		if request.Link {
			result.Result = "linked"
		}
	case pending != nil:
		if pending.Remote == nil {
			return zero, r.failure(ctx, "publication_requires_recovery", pending)
		}
		if remote, err = r.read(ctx, *pending.Remote, pending); err != nil {
			return zero, err
		}
		result.Result = "recovered"
	default:
		if remote, pending, err = r.create(ctx); err != nil {
			return zero, err
		}
		result.Result = "created"
	}
	attempt := ""
	if pending != nil {
		attempt = pending.AttemptUID
	}
	mapping, events, err := r.store.AttachIssuePublication(ctx, db.IssuePublicationAttach{Link: request.Link, Guard: r.claim.Guard, AttemptUID: attempt, Remote: remote, Actor: request.Actor})
	if err != nil {
		if request.Link {
			return zero, err
		}
		return zero, r.failure(ctx, "publication_attachment_failed", pending)
	}
	result.ExternalID = mapping.ExternalID
	if !request.Link {
		result.URL = remote.URL
	}
	return result, p.deliver(ctx, request.ProjectID, events)
}

// create sends the single create and returns the attempt that now holds its
// confirmed identity. Any other outcome is an error naming what to recover.
func (r *publishRun) create(ctx context.Context) (db.IssuePublicationRemote, *db.IssuePublication, error) {
	var zero db.IssuePublicationRemote
	session, err := r.open(ctx, nil)
	if err != nil {
		return zero, nil, err
	}
	attemptUID, err := uid.New()
	if err != nil {
		return zero, nil, err
	}
	var attempt *db.IssuePublication
	var admitErr error
	remote, err := session.Create(ctx, r.claim.Issue, func(admitCtx context.Context) error {
		var begun db.IssuePublication
		if begun, admitErr = r.store.BeginIssuePublication(admitCtx, r.claim.Guard, attemptUID); admitErr == nil {
			attempt = &begun
		}
		return admitErr
	})
	if attempt == nil {
		// Nothing was recorded, so nothing was sent.
		if admitErr != nil {
			return zero, nil, admitErr
		}
		code := "publication_preflight_failed"
		if err == nil {
			code = "publication_not_dispatched"
		}
		return zero, nil, r.failure(ctx, publicationValidationCode(err, code), nil)
	}
	cleanup, done := cleanupContext(ctx)
	defer done()
	if _, rejected := errors.AsType[*DefinitiveCreateError](err); rejected && remote.ExternalID == "" {
		events, clearErr := r.store.ResolveIssuePublication(cleanup, db.IssuePublicationResolve{Guard: r.claim.Guard, AttemptUID: attemptUID, Actor: r.request.Actor, Message: "The provider definitively rejected the create."})
		if clearErr != nil {
			r.keepClaim = true
			return zero, nil, r.failure(ctx, "publication_not_dispatched", attempt)
		}
		if err := r.deliver(ctx, r.request.ProjectID, events); err != nil {
			return zero, nil, err
		}
		return zero, nil, r.failure(ctx, publicationValidationCode(err, "publication_not_dispatched"), nil)
	}
	if remote.ExternalID == "" {
		r.keepClaim = true
		return zero, nil, r.failure(ctx, "publication_create_unconfirmed", attempt)
	}
	if saveErr := r.store.RecordIssuePublicationCreated(cleanup, r.claim.Guard, attemptUID, remote); saveErr != nil {
		r.keepClaim = true
		return zero, nil, r.failure(ctx, "publication_identity_save_failed", attempt)
	}
	attempt.Phase, attempt.Remote = db.IssuePublicationCreated, &remote
	if err != nil {
		return zero, nil, r.failure(ctx, "publication_create_unconfirmed", attempt)
	}
	return remote, attempt, nil
}

func (p *Publisher) deliver(ctx context.Context, projectID int64, events []db.Event) error {
	if len(events) == 0 || p.config.EventSink == nil {
		return nil
	}
	ctx, cancel := cleanupContext(ctx)
	defer cancel()
	return p.config.EventSink(ctx, projectID, events)
}

// Unlink removes a status mapping without contacting the tracker.
func (p *Publisher) Unlink(ctx context.Context, issue db.Issue, provider, actor string) (PublishResult, error) {
	store, ok := p.config.Store.(db.IssuePublicationStore)
	if !ok || p.config.Adapter == nil {
		return PublishResult{}, &PublishError{Code: "publishing_unavailable", Provider: provider}
	}
	m, events, err := store.UnlinkIssueStatus(ctx, db.IssuePublicationClaimParams{ProjectID: issue.ProjectID, IssueID: issue.ID, Provider: provider, StaleBefore: p.config.Clock().UTC().Add(-DefaultStaleLockTTL)}, actor)
	if err != nil {
		return PublishResult{}, err
	}
	return PublishResult{Provider: provider, IssueUID: issue.UID, IssueRef: issue.ShortID, SourceKey: m.Source, ExternalID: m.ExternalID, Result: "unlinked"}, p.deliver(ctx, issue.ProjectID, events)
}
