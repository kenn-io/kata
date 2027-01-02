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
	katauid "go.kenn.io/kata/internal/uid"
)

type importIssueState struct {
	prunedBlocks        map[int64]bool
	item                db.ImportItem
	issue               db.Issue
	created             bool
	sourceNewer         bool
	healed              bool
	presentationUpdated bool
	sourceCurrent       bool
	revisionBumped      bool
	finished            bool
	changedLabels       map[string]bool
	recorded            *db.SourceSnapshot // from the previous import
}

// ImportBatch atomically reconciles one normalized external issue batch.
func (s *Store) ImportBatch(
	ctx context.Context,
	params db.ImportBatchParams,
) (db.ImportBatchResult, []db.Event, error) {
	// Imported provider history belongs to its source, not the request that
	// triggered a foreground sync. The derived context retains cancellation.
	ctx = db.WithoutEventTeammate(ctx)
	if err := db.ValidateImportBatch(params); err != nil {
		return db.ImportBatchResult{}, nil, err
	}
	var result db.ImportBatchResult
	var events []db.Event
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		attemptParams := params
		result = db.ImportBatchResult{
			Source: attemptParams.Source,
			Items:  make([]db.ImportItemResult, 0, len(attemptParams.Items)),
			Errors: []string{},
		}
		events = []db.Event{}
		project, err := scanProject(tx.QueryRowContext(ctx,
			projectSelect+` WHERE id=$1 AND deleted_at IS NULL FOR UPDATE`, attemptParams.ProjectID))
		if err != nil {
			return err
		}
		if err := ensureProjectWritableTx(ctx, tx, attemptParams.ProjectID); err != nil {
			return err
		}
		if err := publications.EnsureImportAllowed(ctx, tx, project.UID, attemptParams.Source); err != nil {
			return err
		}
		if err := validateIssueSyncImportGuardTx(ctx, tx, attemptParams); err != nil {
			return err
		}
		attemptParams, err = normalizeBoundFederationImportActorTx(ctx, tx, attemptParams)
		if err != nil {
			return err
		}

		states := make(map[string]*importIssueState, len(attemptParams.Items))
		bumpedRevisions := map[int64]struct{}{}
		pendingRevisions := map[int64]struct{}{}
		for _, item := range attemptParams.Items {
			var datePatch db.PatchIssueMetadataIn
			state, event, err := s.importIssue(ctx, tx, attemptParams, item, project, &datePatch)
			if err != nil {
				return err
			}
			if event != nil {
				events = append(events, *event)
				if state.finished {
					generated, err := s.advanceRecurrenceTx(ctx, tx, state.issue, attemptParams.Actor, event.ID)
					if err != nil {
						return err
					}
					events = append(events, generated...)
				}
			}
			// Apply dates last so the row and replay agree on updated_at.
			if len(datePatch.Patch) > 0 {
				out, err := s.patchIssueMetadata(ctx, datePatch, func(_ context.Context, run transactionFunc) error { return run(tx) })
				if err != nil {
					return err
				}
				state.issue = out.Issue
				if out.Changed {
					events = append(events, out.Event)
					state.revisionBumped = true
					state.presentationUpdated = true
				}
			}
			states[item.ExternalID] = state
			if state.created || state.revisionBumped {
				bumpedRevisions[state.issue.ID] = struct{}{}
			}
			status := "unchanged"
			switch {
			case state.created:
				result.Created++
				status = "created"
			case state.sourceNewer, state.healed, state.presentationUpdated:
				result.Updated++
				status = "updated"
			default:
				result.Unchanged++
			}
			result.Items = append(result.Items, db.ImportItemResult{
				ExternalID: item.ExternalID, IssueShortID: state.issue.ShortID, Status: status,
			})
		}

		for _, item := range attemptParams.Items {
			state := states[item.ExternalID]
			if state == nil {
				continue
			}
			commentEvents, count, err := s.importComments(ctx, tx, attemptParams, state.issue, item, project)
			if err != nil {
				return err
			}
			events = append(events, commentEvents...)
			result.Comments += count
			if filter, reconcile := db.ImportLabelReconcileFilter(attemptParams, item, state.created, state.sourceNewer, state.sourceCurrent, state.changedLabels); reconcile {
				labelEvents, err := s.reconcileImportLabels(ctx, tx, attemptParams, state.issue, item, project, filter)
				if err != nil {
					return err
				}
				if len(labelEvents) > 0 {
					pendingRevisions[state.issue.ID] = struct{}{}
				}
				events = append(events, labelEvents...)
			}
		}

		recordLinkEvents := func(linkEvents []db.Event) {
			for _, ev := range linkEvents {
				if ev.IssueID != nil {
					pendingRevisions[*ev.IssueID] = struct{}{}
				}
				if ev.RelatedIssueID != nil {
					pendingRevisions[*ev.RelatedIssueID] = struct{}{}
				}
			}
			events = append(events, linkEvents...)
		}
		// Prune every item's dropped links before adding any, so a batch is
		// judged on its end state rather than on the order of its items.
		type plannedLinks struct {
			index int
			state *importIssueState
			item  db.ImportItem
			plan  importLinkPlan
		}
		var linkPlans []plannedLinks
		for i, item := range attemptParams.Items {
			state := states[item.ExternalID]
			if state == nil {
				continue
			}
			filter, reconcile := db.ImportLinkReconcileFilter(
				attemptParams, item, state.created, state.sourceNewer, state.sourceCurrent,
			)
			if !reconcile {
				continue
			}
			linkEvents, plan, err := s.pruneImportLinks(
				ctx, tx, attemptParams, state.issue, item, states, project, filter,
			)
			if err != nil {
				return err
			}
			recordLinkEvents(linkEvents)
			linkPlans = append(linkPlans, plannedLinks{index: i, state: state, item: item, plan: plan})
		}
		for _, planned := range linkPlans {
			linkEvents, count, skipped, err := s.addImportLinks(
				ctx, tx, attemptParams, planned.state.issue, planned.item, states, project, planned.plan,
			)
			if err != nil {
				return err
			}
			recordLinkEvents(linkEvents)
			result.Links += count
			result.Items[planned.index].Reason = skipped
		}
		if len(pendingRevisions) > 0 {
			toBump := make([]int64, 0, len(pendingRevisions))
			for id := range pendingRevisions {
				if _, already := bumpedRevisions[id]; !already {
					toBump = append(toBump, id)
				}
			}
			if err := bumpIssueRevisionsTx(ctx, tx, toBump); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return db.ImportBatchResult{}, nil, err
	}
	return result, events, nil
}

func validateIssueSyncImportGuardTx(ctx context.Context, tx *sql.Tx, params db.ImportBatchParams) error {
	if params.IssueSyncGuard == nil {
		return nil
	}
	guard := params.IssueSyncGuard
	provider := strings.TrimSpace(guard.Provider)
	if guard.BindingID <= 0 || provider == "" || guard.StartedAt.IsZero() {
		return fmt.Errorf("%w: invalid issue sync import guard", db.ErrImportValidation)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE issue_sync_status SET binding_id=binding_id WHERE binding_id=$1`, guard.BindingID); err != nil {
		return fmt.Errorf("lock issue sync import guard: %w", mapSQLError(err, nil))
	}
	if err := rejectFederationSpokeIssueSyncProject(ctx, tx, params.ProjectID); err != nil {
		return err
	}
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT b.id
FROM issue_sync_bindings b
JOIN issue_sync_status s ON s.binding_id=b.id
JOIN projects p ON p.id=b.project_id
WHERE b.id=$1 AND b.project_id=$2 AND b.provider=$3 AND b.enabled=1
  AND p.deleted_at IS NULL AND s.sync_started_at=$4`,
		guard.BindingID, params.ProjectID, provider, formatStoredTime(guard.StartedAt)).Scan(&id)
	if err == nil {
		if guard.BindingUpdatedAt != nil {
			binding, err := scanIssueSyncBinding(tx.QueryRowContext(ctx, issueSyncBindingSelect+` WHERE b.id=$1`, guard.BindingID))
			if err != nil {
				return err
			}
			if !binding.UpdatedAt.Equal(*guard.BindingUpdatedAt) {
				return db.ErrIssueSyncBindingChanged
			}
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check issue sync import guard: %w", mapSQLError(err, nil))
	}
	binding, bindingErr := scanIssueSyncBinding(tx.QueryRowContext(ctx,
		issueSyncBindingSelect+` WHERE b.id=$1`, guard.BindingID))
	if errors.Is(bindingErr, db.ErrNotFound) {
		return db.ErrIssueSyncNotEnabled
	}
	if bindingErr != nil {
		return bindingErr
	}
	if binding.ProjectID != params.ProjectID || binding.Provider != provider || !binding.Enabled {
		return db.ErrIssueSyncNotEnabled
	}
	return db.ErrIssueSyncAlreadyRunning
}

func normalizeBoundFederationImportActorTx(
	ctx context.Context,
	tx *sql.Tx,
	params db.ImportBatchParams,
) (db.ImportBatchParams, error) {
	actor, err := effectiveLocalMutationActorTx(ctx, tx, params.ProjectID, "")
	if err != nil {
		return params, fmt.Errorf("lookup bound federation actor: %w", err)
	}
	if actor == "" {
		return params, nil
	}
	params.Actor = actor
	params.Items = append([]db.ImportItem(nil), params.Items...)
	for index := range params.Items {
		params.Items[index].Author = actor
		if len(params.Items[index].Comments) == 0 {
			continue
		}
		params.Items[index].Comments = append([]db.ImportComment(nil), params.Items[index].Comments...)
		for commentIndex := range params.Items[index].Comments {
			params.Items[index].Comments[commentIndex].Author = actor
		}
	}
	return params, nil
}

func acknowledgeImportStatusObservationTx(
	ctx context.Context,
	tx *sql.Tx,
	batch db.ImportBatchParams,
	mappingID int64,
	incoming db.IssueStatusObservation,
) (db.ImportStatusPlan, error) {
	var raw, observedAt *string
	if err := tx.QueryRowContext(ctx, `SELECT observed_status,CAST(observed_status_at AS TEXT) FROM import_mappings WHERE id=$1 FOR UPDATE`, mappingID).Scan(&raw, &observedAt); err != nil {
		return db.ImportStatusPlan{}, mapSQLError(err, nil)
	}
	state, err := db.DecodeIssueStatusColumns(raw, observedAt, nil, nil)
	if err != nil {
		return db.ImportStatusPlan{}, err
	}
	plan, err := batch.PlanImportStatusObservation(state.Observed, &incoming)
	if err != nil || !plan.Save {
		return db.ImportStatusPlan{}, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE import_mappings SET observed_status=$1,observed_status_at=$2,
 pending_event_uid=CASE WHEN $3 AND EXISTS (SELECT 1 FROM events WHERE uid=import_mappings.pending_event_uid AND type='issue.closed') THEN NULL ELSE pending_event_uid END
 WHERE id=$4`, incoming.Raw, incoming.Version.UTC().Format(time.RFC3339Nano), plan.ClearClose, mappingID)
	if err != nil {
		return db.ImportStatusPlan{}, mapSQLError(err, nil)
	}
	return plan, nil
}

// importTarget locks a mapped issue and loads its last reopen time when needed, zero if it was never reopened.
func importTarget(ctx context.Context, tx *sql.Tx, issueID int64, needReopen bool) (db.Issue, time.Time, error) {
	issue, err := scanIssue(ctx, tx.QueryRowContext(ctx,
		issueSelect+` WHERE i.id=$1 FOR UPDATE OF i`, issueID))
	if err != nil || !needReopen {
		return issue, time.Time{}, err
	}
	var stored string
	err = tx.QueryRowContext(ctx, `SELECT created_at FROM events WHERE issue_uid=$1 AND type='issue.reopened' ORDER BY created_at DESC LIMIT 1`, issue.UID).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return issue, time.Time{}, nil
	}
	if err != nil {
		return db.Issue{}, time.Time{}, fmt.Errorf("load last reopen: %w", mapSQLError(err, nil))
	}
	reopenedAt, err := parseStoredTime(stored)
	return issue, reopenedAt, err
}

func (s *Store) importIssue(
	ctx context.Context,
	tx *sql.Tx,
	params db.ImportBatchParams,
	item db.ImportItem,
	project db.Project,
	datePatch *db.PatchIssueMetadataIn,
) (*importIssueState, *db.Event, error) {
	mapping, found, err := adoptImportMappingTx(
		ctx, tx, params.ProjectID, params.Source, "issue", item.ExternalID, item.LegacyExternalIDs,
	)
	if err != nil {
		return nil, nil, err
	}
	presentationLabels, observedPresentation := params.ReconcileLabelsForUnchanged[item.ExternalID]
	incoming := db.SnapshotImport(params, item)
	if !found {
		issue, event, err := s.insertImportedIssue(ctx, tx, params, item, project)
		if err != nil {
			return nil, nil, err
		}
		createdMapping, err := upsertImportMappingTx(ctx, tx, db.ImportMappingParams{
			Source: params.Source, ExternalID: item.ExternalID, ObjectType: "issue",
			ProjectID: params.ProjectID, IssueID: &issue.ID, SourceSnapshot: incoming, SourceUpdatedAt: &item.UpdatedAt,
		})
		if err != nil {
			return nil, nil, err
		}
		if observation, ok := params.ImportStatusObservations[item.ExternalID]; ok {
			if _, err := acknowledgeImportStatusObservationTx(ctx, tx, params, createdMapping.ID, observation); err != nil {
				return nil, nil, err
			}
		}
		return &importIssueState{item: item, issue: issue, created: true, sourceNewer: true}, &event, nil
	}
	if mapping.IssueID == nil {
		return nil, nil, fmt.Errorf("%w: issue mapping missing issue_id", db.ErrNotFound)
	}
	var statusPlan db.ImportStatusPlan
	observation, hasStatusObservation := params.ImportStatusObservations[item.ExternalID]
	if hasStatusObservation {
		statusPlan, err = acknowledgeImportStatusObservationTx(ctx, tx, params, mapping.ID, observation)
		if err != nil {
			return nil, nil, err
		}
		item.OccurrenceMoved = statusPlan.ClearClose
	}
	existing, reopenedAt, err := importTarget(ctx, tx, *mapping.IssueID, db.ImportNeedsReopenTime(mapping, item, incoming))
	if err != nil {
		return nil, nil, err
	}
	if patch, snapshot := db.ImportedDates(mapping, existing, item); snapshot != nil {
		*datePatch = db.PatchIssueMetadataIn{IssueID: existing.ID, Actor: params.Actor, Patch: patch}
		// Leave the source version for content reconciliation below.
		mapping, err = upsertImportMappingTx(ctx, tx, db.ImportMappingParams{
			ProjectID: params.ProjectID, Source: params.Source, ObjectType: "issue", ExternalID: item.ExternalID,
			IssueID: mapping.IssueID, SourceUpdatedAt: mapping.SourceUpdatedAt, SourceSnapshot: snapshot,
		})
		if err != nil {
			return nil, nil, err
		}
	}
	if params.ManageStatusSeparately && !hasStatusObservation {
		item.Status, item.ClosedReason, item.ClosedAt = existing.Status, existing.ClosedReason, existing.ClosedAt
	} else if hasStatusObservation && db.ImportKeepsNativeWorkflow(existing, item, statusPlan.Apply) {
		item.Status, item.ClosedReason, item.ClosedAt = existing.Status, existing.ClosedReason, existing.ClosedAt
	}
	sourceCurrent := db.ImportSourceCurrent(mapping.SourceUpdatedAt, item.UpdatedAt)
	// Keep older observations from gaining current-version label authority on
	// their next replay. The source timestamp is independent of local edits.
	sourceBehind := mapping.SourceUpdatedAt != nil && mapping.SourceUpdatedAt.After(item.UpdatedAt)
	sourceUpdatedAt := item.UpdatedAt
	if mapping.SourceUpdatedAt != nil && (sourceBehind || ((params.ReconcileLabelsForUnchanged != nil || params.ReconcileStatusForUnchanged) &&
		(mapping.SourceUpdatedAt.After(sourceUpdatedAt) || (params.ReconcileLabelsForUnchanged != nil && !observedPresentation)))) {
		sourceUpdatedAt = *mapping.SourceUpdatedAt
	}
	record := db.ImportBaseline(mapping, item, incoming)
	updateMapping := func(issueID int64) error {
		mappingParams := db.ImportMappingParams{
			Source: params.Source, ExternalID: item.ExternalID, ObjectType: "issue",
			ProjectID: params.ProjectID, IssueID: &issueID, SourceSnapshot: record, SourceUpdatedAt: &sourceUpdatedAt,
		}
		if mapping.IssueID != nil && *mapping.IssueID == issueID && mapping.CommentID == nil && mapping.LinkID == nil && mapping.Label == nil &&
			mapping.SourceUpdatedAt != nil && mapping.SourceUpdatedAt.Equal(sourceUpdatedAt) && record == nil {
			return validateImportMappingAccessTx(ctx, tx, mappingParams, false)
		}
		_, err := upsertImportMappingTx(ctx, tx, mappingParams)
		return err
	}
	if db.ImportAppliesStatusOnly(statusPlan, mapping, existing, item, incoming) {
		updated, event, err := s.updateImportedIssue(ctx, tx, params, db.ImportedStatusOnlyItem(existing, item), existing, project)
		if err != nil {
			return nil, nil, err
		}
		// Record the source version as every other outcome does. A mapping
		// first imported here would otherwise have none, and a provider that
		// later stops tracking the object could not tell its unchanged content
		// from new content.
		if err := updateMapping(updated.ID); err != nil {
			return nil, nil, err
		}
		return &importIssueState{item: item, issue: updated, recorded: mapping.SourceSnapshot, presentationUpdated: true, sourceCurrent: sourceCurrent, revisionBumped: updated.Revision != existing.Revision, finished: db.ImportFinishedIssue(existing, updated)}, &event, nil
	}
	if content, newer := db.ImportedContent(params, mapping, existing, item, incoming, reopenedAt); newer {
		record = incoming
		updated, event, err := s.updateImportedIssue(ctx, tx, params, content, existing, project)
		if err != nil {
			return nil, nil, err
		}
		if err := updateMapping(updated.ID); err != nil {
			return nil, nil, err
		}
		return &importIssueState{item: item, issue: updated, recorded: mapping.SourceSnapshot, sourceNewer: true, revisionBumped: updated.Revision != existing.Revision, finished: db.ImportFinishedIssue(existing, updated), changedLabels: db.ImportChangedLabels(mapping.SourceSnapshot, incoming, presentationLabels)}, &event, nil
	}
	if db.ImportOwnsSameSourceVersionStatus(params, mapping, existing, item, reopenedAt) {
		updated, event, err := s.updateImportedIssue(ctx, tx, params, db.ImportedStatusOnlyItem(existing, item), existing, project)
		if err != nil {
			return nil, nil, err
		}
		if record == nil {
			record = mapping.SourceSnapshot.WithImportedState(incoming)
		}
		if record != nil {
			if err := updateMapping(updated.ID); err != nil {
				return nil, nil, err
			}
		}
		return &importIssueState{item: item, issue: updated, recorded: mapping.SourceSnapshot, presentationUpdated: true, sourceCurrent: sourceCurrent, revisionBumped: updated.Revision != existing.Revision, finished: db.ImportFinishedIssue(existing, updated)}, &event, nil
	}
	if item.CreatedAt.Before(existing.CreatedAt) {
		healed, event, err := s.healImportedCreatedAt(ctx, tx, params, item, existing, project)
		if err != nil {
			return nil, nil, err
		}
		if err := updateMapping(healed.ID); err != nil {
			return nil, nil, err
		}
		return &importIssueState{item: item, issue: healed, recorded: mapping.SourceSnapshot, healed: true, sourceCurrent: sourceCurrent}, &event, nil
	}
	if db.ImportPresentationTitle(mapping, existing, item, incoming) {
		if record == nil {
			record = mapping.SourceSnapshot.WithPresentationTitle(item.Title)
		}
		updated, event, err := s.updateImportedPresentationTitle(ctx, tx, params, item, existing, project)
		if err != nil {
			return nil, nil, err
		}
		if err := updateMapping(updated.ID); err != nil {
			return nil, nil, err
		}
		return &importIssueState{item: item, issue: updated, recorded: mapping.SourceSnapshot, presentationUpdated: true, sourceCurrent: sourceCurrent}, &event, nil
	}
	if err := updateMapping(existing.ID); err != nil {
		return nil, nil, err
	}
	return &importIssueState{item: item, issue: existing, recorded: mapping.SourceSnapshot, sourceCurrent: sourceCurrent}, nil, nil
}

func (s *Store) insertImportedIssue(
	ctx context.Context,
	tx *sql.Tx,
	params db.ImportBatchParams,
	item db.ImportItem,
	project db.Project,
) (db.Issue, db.Event, error) {
	dates, err := composeCreateMetadata(item.ImportDateMetadata())
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	issueUID, err := katauid.New()
	if err != nil {
		return db.Issue{}, db.Event{}, fmt.Errorf("generate issue uid: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, params.ProjectID); err != nil {
		return db.Issue{}, db.Event{}, mapSQLError(err, nil)
	}
	shortID, err := s.resolveShortIDTx(ctx, tx, params.ProjectID, issueUID, "")
	if err != nil {
		return db.Issue{}, db.Event{}, fmt.Errorf("assign import short_id: %w", err)
	}
	createdAt := formatStoredTime(item.CreatedAt)
	updatedAt := formatStoredTime(item.UpdatedAt)
	var closedAt any
	if item.ClosedAt != nil {
		closedAt = formatStoredTime(*item.ClosedAt)
	}
	var issueID int64
	err = tx.QueryRowContext(ctx, `INSERT INTO issues(
uid,project_id,short_id,title,body,status,closed_reason,owner,author,
created_at,updated_at,closed_at,priority,metadata
) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) RETURNING id`,
		issueUID, params.ProjectID, shortID, item.Title, item.Body, item.Status, item.ClosedReason,
		db.NormalizeImportOwner(item.Owner), item.Author, createdAt, updatedAt, closedAt, item.Priority, string(dates)).Scan(&issueID)
	if err != nil {
		return db.Issue{}, db.Event{}, fmt.Errorf("insert imported issue: %w", mapSQLError(err, nil))
	}
	payload, err := json.Marshal(db.IssueDocumentPayload{
		UID: issueUID, ShortID: shortID, Title: item.Title, Body: item.Body,
		Author: item.Author, Owner: db.NormalizeImportOwner(item.Owner), Priority: item.Priority,
		Status: item.Status, ClosedReason: item.ClosedReason, ClosedAt: optionalStoredTime(item.ClosedAt),
		Metadata: dates, CreatedAt: createdAt, UpdatedAt: updatedAt,
		Source: params.Source, ExternalID: item.ExternalID,
	})
	if err != nil {
		return db.Issue{}, db.Event{}, fmt.Errorf("marshal issue.created payload: %w", err)
	}
	event, err := s.insertEventTx(ctx, tx, eventInsert{
		ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
		IssueID: &issueID, IssueUID: &issueUID, Type: "issue.created", Actor: params.Actor,
		Payload: string(payload),
	})
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	issue, err := scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id=$1`, issueID))
	return issue, event, err
}

func (s *Store) updateImportedIssue(
	ctx context.Context,
	tx *sql.Tx,
	params db.ImportBatchParams,
	item db.ImportItem,
	existing db.Issue,
	project db.Project,
) (db.Issue, db.Event, error) {
	if err := rejectExternalRootContentMutationTx(ctx, tx, existing.ID, item.Title != existing.Title || item.Body != existing.Body); err != nil {
		return db.Issue{}, db.Event{}, err
	}
	createdAt := existing.CreatedAt
	if item.CreatedAt.Before(createdAt) {
		createdAt = item.CreatedAt
	}
	bump := ""
	if item.Title != existing.Title || item.Body != existing.Body {
		bump = `,content_revision=content_revision+1`
	}
	owner := db.NormalizeImportOwner(item.Owner)
	if item.Status != existing.Status || !equalStringPointers(owner, existing.Owner) || !equalIntPointers(item.Priority, existing.Priority) || ((item.ClearAssignmentExpiry || item.Status == "closed") && existing.AssignmentExpiresOn != nil) {
		bump += `,revision=revision+1`
	}
	var closedAt any
	if item.ClosedAt != nil {
		closedAt = formatStoredTime(*item.ClosedAt)
	}
	// A new source assignment can make the current claimant permanent
	// even when the owner name stays the same.
	_, err := tx.ExecContext(ctx, `UPDATE issues SET
title=$1,body=$2,status=$3,closed_reason=$4,owner=$5,
assignment_expires_on=CASE WHEN owner IS DISTINCT FROM $5 OR $3='closed' OR $11 THEN NULL ELSE assignment_expires_on END,
created_at=$6,
updated_at=$7,closed_at=$8,priority=$9`+bump+` WHERE id=$10`,
		item.Title, item.Body, item.Status, item.ClosedReason, owner,
		formatStoredTime(createdAt), formatStoredTime(item.UpdatedAt), closedAt, item.Priority, existing.ID, item.ClearAssignmentExpiry)
	if err != nil {
		return db.Issue{}, db.Event{}, fmt.Errorf("update imported issue: %w", mapSQLError(err, nil))
	}
	payload, err := db.ImportedIssueUpdatedPayload(params.Source, item.ExternalID, existing, item)
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	event, err := s.insertEventTx(ctx, tx, eventInsert{
		ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
		IssueID: &existing.ID, IssueUID: &existing.UID, Type: "issue.updated",
		Actor: params.Actor, Payload: payload,
	})
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	updated, err := scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id=$1`, existing.ID))
	return updated, event, err
}

func (s *Store) updateImportedPresentationTitle(
	ctx context.Context,
	tx *sql.Tx,
	params db.ImportBatchParams,
	item db.ImportItem,
	existing db.Issue,
	project db.Project,
) (db.Issue, db.Event, error) {
	if err := rejectExternalRootContentMutationTx(ctx, tx, existing.ID, item.Title != existing.Title); err != nil {
		return db.Issue{}, db.Event{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE issues SET title=$1,content_revision=content_revision+1 WHERE id=$2`, item.Title, existing.ID); err != nil {
		return db.Issue{}, db.Event{}, fmt.Errorf("update imported title: %w", mapSQLError(err, nil))
	}
	payload, err := db.ImportedPresentationTitlePayload(params.Source, item.ExternalID, existing, item)
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	event, err := s.insertEventTx(ctx, tx, eventInsert{
		ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
		IssueID: &existing.ID, IssueUID: &existing.UID, Type: "issue.updated",
		Actor: params.Actor, Payload: payload,
	})
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	updated, err := scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id=$1`, existing.ID))
	return updated, event, err
}

func (s *Store) healImportedCreatedAt(
	ctx context.Context,
	tx *sql.Tx,
	params db.ImportBatchParams,
	item db.ImportItem,
	existing db.Issue,
	project db.Project,
) (db.Issue, db.Event, error) {
	if _, err := tx.ExecContext(ctx,
		`UPDATE issues SET created_at=$1 WHERE id=$2`, formatStoredTime(item.CreatedAt), existing.ID); err != nil {
		return db.Issue{}, db.Event{}, fmt.Errorf("heal imported created_at: %w", mapSQLError(err, nil))
	}
	payload, err := db.ImportedCreatedAtHealedPayload(params.Source, item.ExternalID, existing, item)
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	event, err := s.insertEventTx(ctx, tx, eventInsert{
		ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
		IssueID: &existing.ID, IssueUID: &existing.UID, Type: "issue.updated",
		Actor: params.Actor, Payload: payload,
	})
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	healed, err := scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id=$1`, existing.ID))
	return healed, event, err
}
