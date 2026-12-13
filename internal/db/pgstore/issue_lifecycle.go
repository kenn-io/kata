package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/transcript"
)

// EditIssue changes the requested scalar fields and emits one replayable event.
func (s *Store) EditIssue(ctx context.Context, params db.EditIssueParams) (db.Issue, *db.Event, bool, error) {
	if params.Title == nil && params.Body == nil && params.Owner == nil {
		return db.Issue{}, nil, false, db.ErrNoFields
	}
	var issue db.Issue
	var event *db.Event
	var changed bool
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		issue, event, changed = db.Issue{}, nil, false
		current, project, err := lockedIssueTx(ctx, tx, params.IssueID, false)
		if err != nil {
			return err
		}
		contentChanged := params.Title != nil && *params.Title != current.Title ||
			params.Body != nil && *params.Body != current.Body
		if err := rejectExternalRootContentMutationTx(ctx, tx, current.ID, contentChanged); err != nil {
			return err
		}
		sets := make([]string, 0, 5)
		args := make([]any, 0, 6)
		payload := make(map[string]any)
		ownerChanged := false
		if params.Title != nil && *params.Title != current.Title {
			args = append(args, *params.Title)
			sets = append(sets, fmt.Sprintf("title = $%d", len(args)))
			payload["title"], payload["old_title"] = *params.Title, current.Title
		}
		if params.Body != nil && *params.Body != current.Body {
			args = append(args, *params.Body)
			sets = append(sets, fmt.Sprintf("body = $%d", len(args)))
			payload["body"] = *params.Body
		}
		if params.Owner != nil {
			var next *string
			if *params.Owner != "" {
				value := *params.Owner
				next = &value
			}
			if !equalStringPointers(current.Owner, next) {
				ownerChanged = true
				args = append(args, next)
				sets = append(sets, fmt.Sprintf("owner = $%d", len(args)))
				sets = append(sets, "assignment_expires_on = NULL")
				payload["owner"], payload["old_owner"] = next, current.Owner
			} else if current.AssignmentExpiresOn != nil {
				ownerChanged = true
				args = append(args, next)
				sets = append(sets, fmt.Sprintf("owner = $%d", len(args)))
				sets = append(sets, "assignment_expires_on = NULL")
				payload["owner"], payload["old_owner"] = next, current.Owner
			}
		}
		if len(sets) == 0 {
			issue = current
			return nil
		}
		updatedAt := mutationTimestamp()
		args = append(args, updatedAt)
		sets = append(sets, fmt.Sprintf("updated_at = $%d", len(args)))
		if ownerChanged {
			sets = append(sets, "revision = revision + 1")
		}
		if (params.Title != nil && *params.Title != current.Title) || (params.Body != nil && *params.Body != current.Body) {
			sets = append(sets, "content_revision = content_revision + 1")
		}
		args = append(args, current.ID)
		// Every SET fragment above is a fixed storage-owned literal; caller
		// values remain positional parameters.
		query := `UPDATE issues SET ` + strings.Join(sets, ", ") + fmt.Sprintf(` WHERE id = $%d`, len(args)) // #nosec G202
		if _, err := tx.ExecContext(ctx,
			query, args...); err != nil {
			return mapSQLError(err, nil)
		}
		payload["updated_at"] = updatedAt
		body, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		created, err := s.insertEventTx(ctx, tx, issueEventInput(current, project, "issue.updated", params.Actor, string(body)))
		if err != nil {
			return err
		}
		event, changed = &created, true
		issue, err = scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id = $1`, current.ID))
		return err
	})
	return issue, event, changed, err
}

// UpdateOwner changes assignment state, treating an equal value as a no-op.
func (s *Store) UpdateOwner(ctx context.Context, issueID int64, owner *string, actor string) (db.Issue, *db.Event, bool, error) {
	return s.UpdateOwnerGuarded(ctx, db.UpdateOwnerParams{
		IssueID: issueID, Owner: owner, Actor: actor,
	})
}

// UnassignOwner clears ownership only when expectedOwner is nil or matches the
// current owner. A mismatch returns the current issue without an event.
func (s *Store) UnassignOwner(ctx context.Context, issueID int64, actor string, expectedOwner *string) (db.Issue, *db.Event, bool, error) {
	return s.UpdateOwnerGuarded(ctx, db.UpdateOwnerParams{
		IssueID: issueID, Actor: actor, ExpectedOwner: expectedOwner,
	})
}

// UpdateOwnerGuarded changes or clears ownership with optional revision and
// expected-owner guards.
func (s *Store) UpdateOwnerGuarded(ctx context.Context, p db.UpdateOwnerParams) (db.Issue, *db.Event, bool, error) {
	return s.updateIssueAttribute(ctx, p.IssueID, p.Actor, p.IfMatchRev, func(current db.Issue, updatedAt string) (string, any, string, string, bool, error) {
		if p.ExpectedOwner != nil && !equalStringPointers(current.Owner, p.ExpectedOwner) {
			return "", nil, "", "", false, db.ErrOwnerMismatch
		}
		if equalStringPointers(current.Owner, p.Owner) && current.AssignmentExpiresOn == nil {
			return "", nil, "", "", false, nil
		}
		payload := map[string]any{"owner": p.Owner, "updated_at": updatedAt}
		eventType := "issue.unassigned"
		if p.Owner != nil {
			eventType = "issue.assigned"
		}
		body, err := json.Marshal(payload)
		return "owner", p.Owner, eventType, string(body), true, err
	})
}

// UpdatePriority changes priority state, treating an equal value as a no-op.
func (s *Store) UpdatePriority(ctx context.Context, issueID int64, priority *int64, actor string) (db.Issue, *db.Event, bool, error) {
	return s.UpdatePriorityGuarded(ctx, db.UpdatePriorityParams{
		IssueID: issueID, Priority: priority, Actor: actor,
	})
}

// UpdatePriorityGuarded changes priority state with an optional revision guard.
func (s *Store) UpdatePriorityGuarded(ctx context.Context, p db.UpdatePriorityParams) (db.Issue, *db.Event, bool, error) {
	return s.updateIssueAttribute(ctx, p.IssueID, p.Actor, p.IfMatchRev, func(current db.Issue, updatedAt string) (string, any, string, string, bool, error) {
		if equalIntPointers(current.Priority, p.Priority) {
			return "", nil, "", "", false, nil
		}
		payload := map[string]any{"updated_at": updatedAt}
		eventType := "issue.priority_cleared"
		if current.Priority != nil {
			payload["old_priority"] = *current.Priority
		}
		if p.Priority != nil {
			payload["priority"] = *p.Priority
			eventType = "issue.priority_set"
		}
		body, err := json.Marshal(payload)
		return "priority", p.Priority, eventType, string(body), true, err
	})
}

type issueAttributePlan func(db.Issue, string) (
	column string,
	value any,
	eventType string,
	payload string,
	changed bool,
	err error,
)

func (s *Store) updateIssueAttribute(
	ctx context.Context,
	issueID int64,
	actor string,
	ifMatchRev *int64,
	plan issueAttributePlan,
) (db.Issue, *db.Event, bool, error) {
	var issue db.Issue
	var event *db.Event
	var changed bool
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		issue, event, changed = db.Issue{}, nil, false
		current, project, err := lockedIssueTx(ctx, tx, issueID, false)
		if err != nil {
			return err
		}
		issue = current
		if ifMatchRev != nil && *ifMatchRev != current.Revision {
			return &db.RevisionConflictError{CurrentRevision: current.Revision}
		}
		updatedAt := mutationTimestamp()
		column, value, eventType, payload, shouldChange, err := plan(current, updatedAt)
		if err != nil {
			return err
		}
		if !shouldChange {
			issue = current
			return nil
		}
		var query string
		switch column {
		case "owner":
			query = `UPDATE issues SET owner = $1, assignment_expires_on = NULL, revision = revision + 1, updated_at = $2 WHERE id = $3`
		case "priority":
			query = `UPDATE issues SET priority = $1, revision = revision + 1, updated_at = $2 WHERE id = $3`
		default:
			return fmt.Errorf("unsupported issue attribute %q", column)
		}
		if _, err := tx.ExecContext(ctx, query, value, updatedAt, current.ID); err != nil {
			return mapSQLError(err, nil)
		}
		created, err := s.insertEventTx(ctx, tx, issueEventInput(current, project, eventType, actor, payload))
		if err != nil {
			return err
		}
		event, changed = &created, true
		issue, err = scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id = $1`, current.ID))
		return err
	})
	return issue, event, changed, err
}

func ownerHandedOffTx(ctx context.Context, tx *sql.Tx, issue db.Issue, p db.ClaimOwnerParams) (bool, error) {
	if issue.Owner == nil || p.HandoffActor == "" {
		return false, nil
	}
	var eventType, actor, assignedOwner string
	err := tx.QueryRowContext(ctx, `SELECT type, actor,
		    COALESCE(payload::jsonb ->> 'owner', '')
		FROM events
		WHERE issue_id = $1
		  AND (type IN ('issue.assigned', 'issue.assignment_renewed', 'issue.unassigned')
		    OR (type = 'issue.updated' AND jsonb_exists(payload::jsonb, 'owner')))
		ORDER BY id DESC LIMIT 1`, issue.ID).Scan(&eventType, &actor, &assignedOwner)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, mapSQLError(err, nil)
	}
	return p.HandedOffBy(assignedOwner, eventType, actor), nil
}

// ClaimOwner atomically acquires or renews an assignment. Expired assignments
// are cleared and recorded before the new assignment is written.
func (s *Store) ClaimOwner(ctx context.Context, p db.ClaimOwnerParams) (db.ClaimResult, error) {
	p.Actor = strings.TrimSpace(p.Actor)
	if p.TTL < 0 {
		return db.ClaimResult{}, fmt.Errorf("assignment timeout must not be negative")
	}
	now := p.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	updatedAt := formatStoredTime(now)
	var newExpiry *time.Time
	var newExpiryText any
	if p.TTL > 0 {
		expiresOn := now.Add(p.TTL).UTC()
		newExpiry = &expiresOn
		newExpiryText = formatStoredTime(expiresOn)
	}

	var result db.ClaimResult
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		result = db.ClaimResult{}
		current, project, err := lockedIssueTx(ctx, tx, p.IssueID, false)
		if err != nil {
			return err
		}
		result.Issue = current
		var previousOwner *string
		if current.Owner != nil {
			owner := *current.Owner
			previousOwner = &owner
		}
		appendEvent := func(eventType, eventActor string, payload map[string]any) error {
			body, marshalErr := json.Marshal(payload)
			if marshalErr != nil {
				return marshalErr
			}
			created, insertErr := s.insertEventTx(ctx, tx,
				issueEventInput(current, project, eventType, eventActor, string(body)))
			if insertErr == nil {
				result.Events = append(result.Events, created)
			}
			return insertErr
		}

		if current.Owner != nil && current.AssignmentExpiresOn != nil && !current.AssignmentExpiresOn.After(now) {
			oldOwner := *current.Owner
			oldExpiry := formatStoredTime(*current.AssignmentExpiresOn)
			if _, err := tx.ExecContext(ctx, `UPDATE issues
				SET owner = NULL, assignment_expires_on = NULL, revision = revision + 1, updated_at = $1
				WHERE id = $2`, updatedAt, current.ID); err != nil {
				return mapSQLError(err, nil)
			}
			if err := appendEvent("issue.assignment_expired", "system", map[string]any{
				"previous_owner": oldOwner, "owner": nil,
				"assignment_expires_on": oldExpiry, "updated_at": updatedAt,
			}); err != nil {
				return err
			}
			current.Owner = nil
			current.AssignmentExpiresOn = nil
		}

		handedOff, err := ownerHandedOffTx(ctx, tx, current, p)
		if err != nil {
			return err
		}
		// A handed-off owner is open to any claimant, so none of the checks
		// against the current owner apply.
		if p.IfUnowned && current.Owner != nil && !handedOff {
			result.CurrentOwner = current.Owner
			return db.ErrAlreadyAssigned
		}
		if current.Owner != nil && *current.Owner == p.Actor && p.TTL == 0 && !handedOff {
			result.Issue = current
			return nil
		}
		if current.Owner != nil && *current.Owner != p.Actor && !p.Force && !handedOff {
			result.CurrentOwner = current.Owner
			return db.ErrAlreadyAssigned
		}

		eventType := "issue.assigned"
		payload := map[string]any{"owner": p.Actor, "updated_at": updatedAt}
		if newExpiry != nil {
			payload["assignment_expires_on"] = formatStoredTime(*newExpiry)
		}
		if current.Owner != nil && *current.Owner == p.Actor && current.AssignmentExpiresOn != nil {
			eventType = "issue.assignment_renewed"
			payload["old_assignment_expires_on"] = formatStoredTime(*current.AssignmentExpiresOn)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE issues SET owner = $1, assignment_expires_on = $2, revision = revision + 1, updated_at = $3 WHERE id = $4`,
			p.Actor, newExpiryText, updatedAt, current.ID); err != nil {
			return mapSQLError(err, nil)
		}
		if err := appendEvent(eventType, p.Actor, payload); err != nil {
			return err
		}
		result.Changed = true
		result.PreviousOwner = previousOwner
		result.Issue, err = scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id = $1`, current.ID))
		if err == nil {
			result.Event = &result.Events[len(result.Events)-1]
		}
		return err
	})
	return result, err
}

// CloseIssue returns the primary close event from the endpoint-facing event
// envelope.
func (s *Store) CloseIssue(
	ctx context.Context,
	issueID int64,
	reason string,
	actor string,
	message string,
	evidence []db.Evidence,
) (db.Issue, *db.Event, bool, error) {
	issue, events, changed, err := s.CloseIssueWithEvents(ctx, issueID, reason, actor, message, evidence)
	if err != nil || len(events) == 0 {
		return issue, nil, changed, err
	}
	return issue, &events[0], changed, nil
}

// CloseIssueWithEvents returns the ordered event envelope for a close.
func (s *Store) CloseIssueWithEvents(
	ctx context.Context,
	issueID int64,
	reason string,
	actor string,
	message string,
	evidence []db.Evidence,
) (db.Issue, []db.Event, bool, error) {
	return s.CloseIssueGuarded(ctx, db.CloseIssueParams{
		IssueID: issueID, Reason: reason, Actor: actor, Message: message, Evidence: evidence,
	})
}

// CloseIssueGuarded applies the close and its optional revision precondition in
// the same transaction, then returns every event committed by that mutation.
func (s *Store) CloseIssueGuarded(
	ctx context.Context, p db.CloseIssueParams,
) (db.Issue, []db.Event, bool, error) {
	return s.closeIssueWithEvents(
		ctx, p, s.withSerializableTx,
	)
}

func (s *Store) closeIssueWithEvents(
	ctx context.Context,
	p db.CloseIssueParams,
	runTx func(context.Context, transactionFunc) error,
) (db.Issue, []db.Event, bool, error) {
	if p.Reason == "" {
		return db.Issue{}, nil, false, fmt.Errorf("close reason is required")
	}
	var issue db.Issue
	var events []db.Event
	var changed bool
	err := runTx(ctx, func(tx *sql.Tx) error {
		issue, events, changed = db.Issue{}, nil, false
		current, project, err := lockedIssueTx(ctx, tx, p.IssueID, false)
		if err != nil {
			return err
		}
		if s.closeAfterLockStage != nil {
			if err := s.closeAfterLockStage(ctx); err != nil {
				return err
			}
		}
		if p.ExpectedProjectID != 0 && current.ProjectID != p.ExpectedProjectID {
			return db.ErrIssueProjectChanged
		}
		if p.IfMatchRev != nil && current.Revision != *p.IfMatchRev {
			return &db.RevisionConflictError{CurrentRevision: current.Revision}
		}
		if current.Status == "closed" {
			issue = current
			return nil
		}
		if p.DisallowRecurrenceEffects && p.Reason == "done" && current.RecurrenceID != nil && current.OccurrenceKey != nil {
			return db.ErrRecurrenceEffectsForbidden
		}
		var hasOpenChildren bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
          SELECT 1 FROM links l JOIN issues child ON child.id = l.from_issue_id
          JOIN projects cp ON cp.id = child.project_id
          WHERE l.type = 'parent' AND l.to_issue_id = $1 AND child.status = 'open'
            AND child.deleted_at IS NULL AND cp.deleted_at IS NULL)`, current.ID).Scan(&hasOpenChildren); err != nil {
			return mapSQLError(err, nil)
		}
		if hasOpenChildren {
			return db.ErrOpenChildren
		}
		if err := db.CheckEvidenceTargetsTx(ctx, tx, p.Evidence); err != nil {
			return err
		}
		evidence, err := db.ResolveAttachmentEvidence(current, p.Evidence)
		if err != nil {
			return err
		}
		if err := db.ValidateFileEvidence(evidence); err != nil {
			return err
		}
		if err := s.checkCloseVerificationTx(ctx, tx, current, p.Reason, evidence, p.VerificationFenceEventID); err != nil {
			if errors.Is(err, db.ErrConfirmationRequired) || errors.Is(err, db.ErrVerificationStale) {
				return err
			}
			return mapSQLError(err, nil)
		}
		closedAt := mutationTimestamp()
		if _, err := tx.ExecContext(ctx, `UPDATE issues SET status = 'closed', revision = revision + 1, closed_reason = $1,
		  assignment_expires_on = NULL, closed_at = $2, updated_at = $2 WHERE id = $3`, p.Reason, closedAt, current.ID); err != nil {
			return mapSQLError(err, nil)
		}
		parentUID, parentShortID := new(string), new(string)
		var foundParentUID, foundParentShortID string
		parentErr := tx.QueryRowContext(ctx, `SELECT parent.uid, parent.short_id
          FROM links l JOIN issues parent ON parent.id = l.to_issue_id
          WHERE l.type = 'parent' AND l.from_issue_id = $1`, current.ID).
			Scan(&foundParentUID, &foundParentShortID)
		if parentErr == nil {
			parentUID, parentShortID = &foundParentUID, &foundParentShortID
		} else if !errors.Is(parentErr, sql.ErrNoRows) {
			return mapSQLError(parentErr, nil)
		}
		body, err := json.Marshal(struct {
			Reason                 string                 `json:"reason"`
			ClosedAt               string                 `json:"closed_at"`
			ActorSubject           string                 `json:"actor_subject,omitempty"`
			Message                string                 `json:"message,omitempty"`
			Evidence               []db.Evidence          `json:"evidence,omitempty"`
			Transcript             *transcript.Transcript `json:"transcript,omitempty"`
			ParentUID              *string                `json:"parent_uid,omitzero"`
			ParentShortID          *string                `json:"parent_short_id,omitzero"`
			IdempotencyKey         string                 `json:"idempotency_key,omitempty"`
			IdempotencyFingerprint string                 `json:"idempotency_fingerprint,omitempty"`
		}{
			Reason: p.Reason, ClosedAt: closedAt, ActorSubject: db.CloseActorSubject(p.ActorSubject), Message: p.Message, Evidence: evidence,
			Transcript: p.Transcript,
			ParentUID:  parentUID, ParentShortID: parentShortID,
			IdempotencyKey: p.IdempotencyKey, IdempotencyFingerprint: p.IdempotencyFingerprint,
		})
		if err != nil {
			return err
		}
		created, err := s.insertEventTx(ctx, tx,
			issueEventInput(current, project, "issue.closed", p.Actor, string(body)))
		if err != nil {
			return err
		}
		if err := enqueueIssueStatusIntentTx(ctx, tx, created); err != nil {
			return err
		}

		events, changed = []db.Event{created}, true
		auditEvents, err := s.annotateClaimWorkMutationTx(ctx, tx, claimWorkMutationInput{
			Project: project, Issue: current, EventType: "issue.closed", Actor: p.Actor,
			HolderInstanceUID: s.InstanceUID(), OffendingEventUID: created.UID,
		})
		if err != nil {
			return err
		}
		events = append(events, auditEvents...)
		lastEventID := created.ID
		if len(auditEvents) > 0 {
			lastEventID = auditEvents[len(auditEvents)-1].ID
		}
		if p.Reason == "done" && current.RecurrenceID != nil && current.OccurrenceKey != nil {
			if _, err := s.materializeNextTx(
				db.WithoutEventTeammate(ctx), tx, *current.RecurrenceID, *current.OccurrenceKey, p.Actor,
			); err != nil {
				return fmt.Errorf("materialize next recurrence: %w", err)
			}
			generated, err := eventsAfterTx(ctx, tx, lastEventID)
			if err != nil {
				return fmt.Errorf("load recurrence materialization events: %w", err)
			}
			events = append(events, generated...)
		}
		unlabeled, err := s.detachLabelTx(ctx, tx, current, project, "issue.unlabeled", "needs-review", p.Actor, closedAt)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return err
		}
		if err == nil {
			events = append(events, unlabeled)
		}

		issue, err = scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id = $1`, current.ID))
		if err == nil && *parentUID != "" {
			queryErr := tx.QueryRowContext(ctx, `SELECT parent.id FROM issues parent JOIN projects p ON p.id = parent.project_id
				WHERE parent.uid = $1 AND parent.status = 'open' AND parent.deleted_at IS NULL AND p.deleted_at IS NULL
				AND NOT EXISTS (SELECT 1 FROM links l JOIN issues child ON child.id = l.from_issue_id
				JOIN projects cp ON cp.id = child.project_id WHERE l.type = 'parent' AND l.to_issue_id = parent.id
				AND child.status = 'open' AND child.deleted_at IS NULL AND cp.deleted_at IS NULL)`, *parentUID).Scan(&events[0].ReadyParentID)
			if queryErr != nil && !errors.Is(queryErr, sql.ErrNoRows) {
				return mapSQLError(queryErr, nil)
			}
		}
		return err
	})
	return issue, events, changed, err
}

func (s *Store) checkCloseVerificationTx(
	ctx context.Context,
	tx *sql.Tx,
	current db.Issue,
	reason string,
	evidence []db.Evidence,
	fenceEventID *int64,
) error {
	bind := func(n int) string { return fmt.Sprintf("$%d", n) }
	if fenceEventID == nil {
		return db.CheckCloseVerificationTx(ctx, tx, current, reason, evidence, nil, `(payload::jsonb->>'from_project_uid')`, bind)
	}
	// Acquire the event sequence lock before checking the fence and keep it
	// through close commit. Every concurrent event writer and purge holds this
	// lock before committing, so reading the fence on a fresh READ COMMITTED
	// connection sees all mutations committed after this transaction's
	// serializable snapshot began and prevents new ones until close commits.
	if err := lockEventSequenceTx(ctx, tx); err != nil {
		return err
	}
	if s.eventClockDB == nil {
		return errors.New("postgres event clock reader is unavailable")
	}
	reader, err := s.eventClockDB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = reader.Rollback() }()
	if _, err := reader.ExecContext(ctx, `LOCK TABLE events IN ACCESS SHARE MODE NOWAIT`); err != nil {
		return err
	}
	if err := db.CheckCloseVerificationTx(ctx, reader, current, reason, evidence, fenceEventID, `(payload::jsonb->>'from_project_uid')`, bind); err != nil {
		return err
	}
	return reader.Commit()
}

// ReopenIssue clears close state; an already-open issue is a no-op.
func (s *Store) ReopenIssue(ctx context.Context, issueID int64, actor string) (db.Issue, *db.Event, bool, error) {
	return s.transitionIssue(ctx, issueID, actor, "", nil, false)
}

// ReopenIssueGuarded clears close state with an optional revision guard.
func (s *Store) ReopenIssueGuarded(ctx context.Context, p db.ReopenIssueParams) (db.Issue, *db.Event, bool, error) {
	return s.transitionIssue(ctx, p.IssueID, p.Actor, "", p.IfMatchRev, false)
}

// SoftDeleteIssue hides an issue while retaining all dependent state. A
// non-empty reason is recorded on its issue.soft_deleted event.
func (s *Store) SoftDeleteIssue(ctx context.Context, issueID int64, actor, reason string) (db.Issue, *db.Event, bool, error) {
	return s.transitionIssue(ctx, issueID, actor, reason, nil, true)
}

// RestoreIssue makes a soft-deleted issue visible again.
func (s *Store) RestoreIssue(ctx context.Context, issueID int64, actor string) (db.Issue, *db.Event, bool, error) {
	var issue db.Issue
	var event *db.Event
	var changed bool
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		issue, event, changed = db.Issue{}, nil, false
		current, project, err := lockedIssueTx(ctx, tx, issueID, true)
		if err != nil {
			return err
		}
		if current.DeletedAt == nil {
			issue = current
			return nil
		}
		restoredAt := mutationTimestamp()
		if _, err := tx.ExecContext(ctx,
			`UPDATE issues SET deleted_at = NULL, updated_at = $1 WHERE id = $2`, restoredAt, current.ID); err != nil {
			return mapSQLError(err, nil)
		}
		body, err := json.Marshal(map[string]any{"restored_at": restoredAt, "updated_at": restoredAt})
		if err != nil {
			return err
		}
		created, err := s.insertEventTx(ctx, tx, issueEventInput(current, project, "issue.restored", actor, string(body)))
		if err != nil {
			return err
		}
		event, changed = &created, true
		issue, err = scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id = $1`, current.ID))
		return err
	})
	return issue, event, changed, err
}

func (s *Store) transitionIssue(ctx context.Context, issueID int64, actor, deleteReason string, ifMatchRev *int64, deleteIssue bool) (db.Issue, *db.Event, bool, error) {
	var issue db.Issue
	var event *db.Event
	var changed bool
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		issue, event, changed = db.Issue{}, nil, false
		current, project, err := lockedIssueTx(ctx, tx, issueID, deleteIssue)
		if err != nil {
			return err
		}
		if ifMatchRev != nil && *ifMatchRev != current.Revision {
			return &db.RevisionConflictError{CurrentRevision: current.Revision}
		}
		if deleteIssue {
			if err := publications.EnsureNoPending(ctx, tx, current.ProjectID, current.ID); err != nil {
				return err
			}
		}
		if deleteIssue && current.DeletedAt != nil || !deleteIssue && current.Status == "open" {
			issue = current
			return nil
		}
		if !deleteIssue {
			if err := rejectReopenDuringExternalRootClaimTx(ctx, tx, current.ID); err != nil {
				return err
			}
		}
		if deleteIssue {
			if err := rejectExternalRootContentMutationTx(ctx, tx, current.ID, true); err != nil {
				return err
			}
		}
		at := mutationTimestamp()
		eventType := "issue.reopened"
		payload := map[string]any{"reopened_at": at, "updated_at": at}
		statement := `UPDATE issues SET status = 'open', revision = revision + 1, closed_reason = NULL, closed_at = NULL, updated_at = $1 WHERE id = $2`
		if deleteIssue {
			eventType = "issue.soft_deleted"
			payload = map[string]any{"deleted_at": at}
			if deleteReason != "" {
				payload["reason"] = deleteReason
			}
			statement = `UPDATE issues SET deleted_at = $1, updated_at = $1 WHERE id = $2`
		}
		if _, err := tx.ExecContext(ctx, statement, at, current.ID); err != nil {
			return mapSQLError(err, nil)
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		created, err := s.insertEventTx(ctx, tx, issueEventInput(current, project, eventType, actor, string(body)))
		if err != nil {
			return err
		}
		if eventType == "issue.reopened" {
			if err := enqueueIssueStatusIntentTx(ctx, tx, created); err != nil {
				return err
			}
		}
		event, changed = &created, true
		issue, err = scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id = $1`, current.ID))
		return err
	})
	return issue, event, changed, err
}

func lockedIssueTx(ctx context.Context, tx *sql.Tx, issueID int64, includeDeleted bool) (db.Issue, db.Project, error) {
	query := issueSelect + ` WHERE i.id = $1`
	if !includeDeleted {
		query += ` AND i.deleted_at IS NULL`
	}
	query += ` FOR UPDATE OF i`
	issue, err := scanIssue(ctx, tx.QueryRowContext(ctx, query, issueID))
	if err != nil {
		return db.Issue{}, db.Project{}, err
	}
	project, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = $1 FOR SHARE`, issue.ProjectID))
	if err != nil {
		return db.Issue{}, db.Project{}, err
	}
	if project.DeletedAt != nil {
		return db.Issue{}, db.Project{}, db.ErrNotFound
	}
	if err := db.CheckProjectAccessTransaction(ctx, tx, project.UID); err != nil {
		return db.Issue{}, db.Project{}, err
	}
	if err := ensureProjectWritableTx(ctx, tx, project.ID); err != nil {
		return db.Issue{}, db.Project{}, err
	}
	return issue, project, nil
}

func issueEventInput(issue db.Issue, project db.Project, eventType, actor, payload string) eventInsert {
	return eventInsert{
		ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
		IssueID: &issue.ID, IssueUID: &issue.UID, Type: eventType, Actor: actor, Payload: payload,
	}
}

func mutationTimestamp() string { return nowStoredTimestamp() }

func equalStringPointers(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func equalIntPointers(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}
