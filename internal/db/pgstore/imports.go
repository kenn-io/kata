package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	katauid "go.kenn.io/kata/internal/uid"
)

type importIssueState struct {
	item                db.ImportItem
	issue               db.Issue
	created             bool
	sourceNewer         bool
	healed              bool
	presentationUpdated bool
	sourceCurrent       bool
	revisionBumped      bool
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
			state, event, err := s.importIssue(ctx, tx, attemptParams, item, project)
			if err != nil {
				return err
			}
			if event != nil {
				events = append(events, *event)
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
			if filter, reconcile := db.ImportLabelReconcileFilter(attemptParams, item, state.created, state.sourceNewer, state.sourceCurrent); reconcile {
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
			state *importIssueState
			item  db.ImportItem
			plan  importLinkPlan
		}
		var linkPlans []plannedLinks
		for _, item := range attemptParams.Items {
			state := states[item.ExternalID]
			if state == nil {
				continue
			}
			filter, reconcile := db.ImportLinkReconcileFilter(
				attemptParams, item, state.created, state.sourceNewer,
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
			linkPlans = append(linkPlans, plannedLinks{state: state, item: item, plan: plan})
		}
		for _, planned := range linkPlans {
			linkEvents, count, err := s.addImportLinks(
				ctx, tx, attemptParams, planned.state.issue, planned.item, states, project, planned.plan,
			)
			if err != nil {
				return err
			}
			recordLinkEvents(linkEvents)
			result.Links += count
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
	mappingID int64,
	incoming db.IssueStatusObservation,
	fresh bool,
) (bool, bool, error) {
	var raw, observedAt, pending *string
	if err := tx.QueryRowContext(ctx, `SELECT observed_status,CAST(observed_status_at AS TEXT),pending_event_uid FROM import_mappings WHERE id=$1 FOR UPDATE`, mappingID).Scan(&raw, &observedAt, &pending); err != nil {
		return false, false, mapSQLError(err, nil)
	}
	state, err := db.DecodeIssueStatusColumns(raw, observedAt, pending, nil, nil)
	if err != nil {
		return false, false, err
	}
	if fresh && pending != nil {
		return false, false, nil
	}
	accepted, newer, write, err := db.PlanImportStatusRead(state.Observed, incoming, fresh)
	if err != nil {
		return false, false, err
	}
	if !write {
		return newer, accepted, nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE import_mappings SET observed_status=$1,observed_status_at=$2 WHERE id=$3`, incoming.Raw, incoming.Version.UTC().Format(time.RFC3339Nano), mappingID)
	if err != nil {
		return false, false, mapSQLError(err, nil)
	}
	return newer, accepted, nil
}

func (s *Store) importIssue(
	ctx context.Context,
	tx *sql.Tx,
	params db.ImportBatchParams,
	item db.ImportItem,
	project db.Project,
) (*importIssueState, *db.Event, error) {
	mapping, found, err := adoptImportMappingTx(
		ctx, tx, params.ProjectID, params.Source, "issue", item.ExternalID, item.LegacyExternalIDs,
	)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		issue, event, err := s.insertImportedIssue(ctx, tx, params, item, project)
		if err != nil {
			return nil, nil, err
		}
		createdMapping, err := upsertImportMappingTx(ctx, tx, db.ImportMappingParams{
			Source: params.Source, ExternalID: item.ExternalID, ObjectType: "issue",
			ProjectID: params.ProjectID, IssueID: &issue.ID, SourceUpdatedAt: &item.UpdatedAt,
		})
		if err != nil {
			return nil, nil, err
		}
		_, isPresentationItem := params.ReconcileLabelsForUnchanged[item.ExternalID]
		if !params.ManageStatusSeparately && (params.ReconcileLabelsForUnchanged == nil || isPresentationItem) {
			if _, err := tx.ExecContext(ctx, `UPDATE import_mappings SET observed_effective_status=$1 WHERE id=$2`, item.Status, createdMapping.ID); err != nil {
				return nil, nil, err
			}
		}
		if observation, ok := params.ImportStatusObservations[item.ExternalID]; ok {
			if _, _, err := acknowledgeImportStatusObservationTx(ctx, tx, createdMapping.ID, observation, params.IssueSyncGuard != nil); err != nil {
				return nil, nil, err
			}
		}
		return &importIssueState{item: item, issue: issue, created: true, sourceNewer: true}, &event, nil
	}
	if mapping.IssueID == nil {
		return nil, nil, fmt.Errorf("%w: issue mapping missing issue_id", db.ErrNotFound)
	}
	sourceStatus := item.Status
	// A live, claimed content observation can classify the source independently
	// of the issue's local workflow. Synthetic link-only rows have no authority.
	_, statusItem := params.ReconcileLabelsForUnchanged[item.ExternalID]
	_, explicitStatus := params.ImportStatusObservations[item.ExternalID]
	statusEligible := params.IssueSyncGuard != nil && !params.ManageStatusSeparately && !explicitStatus &&
		(params.ReconcileLabelsForUnchanged == nil || statusItem) && mapping.SourceUpdatedAt != nil &&
		(item.UpdatedAt.After(*mapping.SourceUpdatedAt) || (params.ReconcileStatusForUnchanged && db.SameImportTimestamp(item.UpdatedAt, *mapping.SourceUpdatedAt)))
	var previousEffective *string
	if statusEligible {
		previousEffective, statusEligible, err = db.RecordImportEffectiveStatus(ctx, tx, mapping.ID, item.Status)
		if err != nil {
			return nil, nil, err
		}
	}
	newStatusObservation := false
	observation, hasStatusObservation := params.ImportStatusObservations[item.ExternalID]
	if hasStatusObservation {
		var accepted bool
		newStatusObservation, accepted, err = acknowledgeImportStatusObservationTx(ctx, tx, mapping.ID, observation, params.IssueSyncGuard != nil)
		if err != nil {
			return nil, nil, err
		}
		if accepted && params.IssueSyncGuard != nil && (params.ReconcileLabelsForUnchanged == nil || statusItem) {
			previousEffective, statusEligible, err = db.RecordImportEffectiveStatus(ctx, tx, mapping.ID, item.Status)
			if err != nil {
				return nil, nil, err
			}
			if !statusEligible || (previousEffective != nil && *previousEffective == item.Status) {
				newStatusObservation = false
			}
		}
	}
	existing, err := scanIssue(ctx, tx.QueryRowContext(ctx,
		issueSelect+` WHERE i.id=$1 AND i.deleted_at IS NULL FOR UPDATE OF i`, *mapping.IssueID))
	if err != nil {
		return nil, nil, err
	}
	if params.ManageStatusSeparately {
		item.Status, item.ClosedReason, item.ClosedAt = existing.Status, existing.ClosedReason, existing.ClosedAt
	} else if hasStatusObservation && db.ImportKeepsNativeWorkflow(existing, item, newStatusObservation) {
		item.Status, item.ClosedReason, item.ClosedAt = existing.Status, existing.ClosedReason, existing.ClosedAt
	}
	sourceTransition := statusEligible && previousEffective != nil && *previousEffective != sourceStatus
	var sourceTarget string
	if sourceTransition {
		sourceTarget = sourceStatus
	}
	if sourceTransition && sourceStatus == existing.Status {
		item.ClosedReason, item.ClosedAt = existing.ClosedReason, existing.ClosedAt
	}
	if statusEligible && previousEffective != nil && *previousEffective == sourceStatus && sourceStatus != existing.Status {
		item.Status, item.ClosedReason, item.ClosedAt = existing.Status, existing.ClosedReason, existing.ClosedAt
	}
	sourceCurrent := mapping.SourceUpdatedAt != nil &&
		(db.SameImportTimestamp(*mapping.SourceUpdatedAt, item.UpdatedAt) || item.UpdatedAt.After(*mapping.SourceUpdatedAt))
	// Keep older observations from gaining current-version label authority on
	// their next replay. The source timestamp is independent of local edits.
	sourceBehind := mapping.SourceUpdatedAt != nil && mapping.SourceUpdatedAt.After(item.UpdatedAt)
	sourceUpdatedAt := item.UpdatedAt
	_, observedPresentation := params.ReconcileLabelsForUnchanged[item.ExternalID]
	if mapping.SourceUpdatedAt != nil && (sourceBehind || ((params.ReconcileLabelsForUnchanged != nil || params.ReconcileStatusForUnchanged) &&
		(mapping.SourceUpdatedAt.After(sourceUpdatedAt) || (params.ReconcileLabelsForUnchanged != nil && !observedPresentation)))) {
		sourceUpdatedAt = *mapping.SourceUpdatedAt
	}
	updateMapping := func(issueID int64) error {
		mappingParams := db.ImportMappingParams{
			Source: params.Source, ExternalID: item.ExternalID, ObjectType: "issue",
			ProjectID: params.ProjectID, IssueID: &issueID, SourceUpdatedAt: &sourceUpdatedAt,
		}
		if mapping.IssueID != nil && *mapping.IssueID == issueID && mapping.CommentID == nil && mapping.LinkID == nil && mapping.Label == nil &&
			mapping.SourceUpdatedAt != nil && mapping.SourceUpdatedAt.Equal(sourceUpdatedAt) {
			return validateImportMappingAccessTx(ctx, tx, mappingParams, false)
		}
		_, err := upsertImportMappingTx(ctx, tx, mappingParams)
		return err
	}
	if db.ImportAppliesStatusOnly(newStatusObservation, sourceTransition, mapping, existing, item) {
		updated, event, err := s.updateImportedIssue(ctx, tx, params, db.ImportedStatusAndOwnerItem(params, mapping, existing, item), existing, project, sourceTarget)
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
		return &importIssueState{item: item, issue: updated, presentationUpdated: true, sourceCurrent: sourceCurrent, revisionBumped: updated.Revision != existing.Revision}, &event, nil
	}
	if !sourceBehind && item.UpdatedAt.After(existing.UpdatedAt) {
		updated, event, err := s.updateImportedIssue(ctx, tx, params, item, existing, project, sourceTarget)
		if err != nil {
			return nil, nil, err
		}
		if err := updateMapping(updated.ID); err != nil {
			return nil, nil, err
		}
		return &importIssueState{item: item, issue: updated, sourceNewer: true, revisionBumped: updated.Revision != existing.Revision}, &event, nil
	}
	if db.ImportOwnsNewerSourceVersionOwner(params, mapping, existing, item) {
		updated, event, err := s.updateImportedIssue(ctx, tx, params, db.ImportedOwnerOnlyItem(existing, item), existing, project, sourceTarget)
		if err != nil {
			return nil, nil, err
		}
		if _, err := upsertImportMappingTx(ctx, tx, db.ImportMappingParams{
			Source: params.Source, ExternalID: item.ExternalID, ObjectType: "issue",
			ProjectID: params.ProjectID, IssueID: &updated.ID, SourceUpdatedAt: &sourceUpdatedAt,
		}); err != nil {
			return nil, nil, err
		}
		return &importIssueState{item: item, issue: updated, presentationUpdated: true, sourceCurrent: sourceCurrent, revisionBumped: updated.Revision != existing.Revision}, &event, nil
	}
	if db.ImportOwnsSameSourceVersionStatus(params, mapping, existing, item) {
		updated, event, err := s.updateImportedIssue(ctx, tx, params, db.ImportedStatusOnlyItem(existing, item), existing, project, sourceTarget)
		if err != nil {
			return nil, nil, err
		}
		return &importIssueState{item: item, issue: updated, presentationUpdated: true, sourceCurrent: sourceCurrent, revisionBumped: updated.Revision != existing.Revision}, &event, nil
	}
	if item.CreatedAt.Before(existing.CreatedAt) {
		healed, event, err := s.healImportedCreatedAt(ctx, tx, params, item, existing, project, sourceTarget)
		if err != nil {
			return nil, nil, err
		}
		if err := updateMapping(healed.ID); err != nil {
			return nil, nil, err
		}
		return &importIssueState{item: item, issue: healed, healed: true, sourceCurrent: sourceCurrent}, &event, nil
	}
	if db.ImportOwnsSameSourceVersionTitle(mapping, existing, item) {
		updated, event, err := s.updateImportedPresentationTitle(ctx, tx, params, item, existing, project, sourceTarget)
		if err != nil {
			return nil, nil, err
		}
		if err := updateMapping(updated.ID); err != nil {
			return nil, nil, err
		}
		return &importIssueState{item: item, issue: updated, presentationUpdated: true, sourceCurrent: sourceCurrent}, &event, nil
	}
	if err := updateMapping(existing.ID); err != nil {
		return nil, nil, err
	}
	if sourceTransition {
		eligible, err := hasIssueStatusSiblingTx(ctx, tx, existing.ID, params.ProjectID, params.Source)
		if err != nil {
			return nil, nil, err
		}
		if eligible {
			body, err := json.Marshal(map[string]any{"source": params.Source, "external_id": item.ExternalID, "updated_at": existing.UpdatedAt.UTC().Format(db.EventTimestampFormat), "status_sync_version": 1, "status_sync_target": sourceStatus})
			if err != nil {
				return nil, nil, err
			}
			event, err := s.insertEventTx(ctx, tx, eventInsert{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, IssueID: &existing.ID, IssueUID: &existing.UID, Type: "issue.updated", Actor: params.Actor, Payload: string(body)})
			if err != nil {
				return nil, nil, err
			}
			if err := enqueueIssueStatusIntentTx(ctx, tx, event, params.Source); err != nil {
				return nil, nil, err
			}
			return &importIssueState{item: item, issue: existing, sourceCurrent: sourceCurrent}, &event, nil
		}
	}
	return &importIssueState{item: item, issue: existing, sourceCurrent: sourceCurrent}, nil, nil
}

func (s *Store) insertImportedIssue(
	ctx context.Context,
	tx *sql.Tx,
	params db.ImportBatchParams,
	item db.ImportItem,
	project db.Project,
) (db.Issue, db.Event, error) {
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
created_at,updated_at,closed_at,priority
) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) RETURNING id`,
		issueUID, params.ProjectID, shortID, item.Title, item.Body, item.Status, item.ClosedReason,
		db.NormalizeImportOwner(item.Owner), item.Author, createdAt, updatedAt, closedAt, item.Priority).Scan(&issueID)
	if err != nil {
		return db.Issue{}, db.Event{}, fmt.Errorf("insert imported issue: %w", mapSQLError(err, nil))
	}
	payload, err := json.Marshal(db.IssueDocumentPayload{
		UID: issueUID, ShortID: shortID, Title: item.Title, Body: item.Body,
		Author: item.Author, Owner: db.NormalizeImportOwner(item.Owner), Priority: item.Priority,
		Status: item.Status, ClosedReason: item.ClosedReason, ClosedAt: optionalStoredTime(item.ClosedAt),
		Metadata: jsontext.Value(`{}`), CreatedAt: createdAt, UpdatedAt: updatedAt,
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
	sourceTarget string,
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
	if item.Status != existing.Status || !equalStringPointers(owner, existing.Owner) || !equalIntPointers(item.Priority, existing.Priority) || (item.Status == "closed" && existing.AssignmentExpiresOn != nil) {
		bump += `,revision=revision+1`
	}
	var closedAt any
	if item.ClosedAt != nil {
		closedAt = formatStoredTime(*item.ClosedAt)
	}
	// Preserve a timed owner while it is open, but make ownership permanent
	// when the source closes the issue. `owner` in the CASE reads the
	// pre-update value.
	_, err := tx.ExecContext(ctx, `UPDATE issues SET
title=$1,body=$2,status=$3,closed_reason=$4,owner=$5,
assignment_expires_on=CASE WHEN owner IS DISTINCT FROM $5 OR $3='closed' THEN NULL ELSE assignment_expires_on END,
created_at=$6,
updated_at=$7,closed_at=$8,priority=$9`+bump+` WHERE id=$10`,
		item.Title, item.Body, item.Status, item.ClosedReason, owner,
		formatStoredTime(createdAt), formatStoredTime(item.UpdatedAt), closedAt, item.Priority, existing.ID)
	if err != nil {
		return db.Issue{}, db.Event{}, fmt.Errorf("update imported issue: %w", mapSQLError(err, nil))
	}
	payload, err := db.ImportedIssueUpdatedPayload(params.Source, item.ExternalID, existing, item)
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	payload, err = db.WithImportStatusTarget(payload, sourceTarget)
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
	// A status change arriving from this source queues a write on the issue's
	// other two-way mappings.
	if params.IssueSyncGuard != nil && (item.Status != existing.Status || sourceTarget != "") {
		// The accepted source status supersedes an older write to that source.
		if _, err := tx.ExecContext(ctx, `UPDATE import_mappings SET pending_event_uid=NULL WHERE issue_id=$1 AND project_id=$2 AND source=$3 AND object_type='issue'`, existing.ID, params.ProjectID, params.Source); err != nil {
			return db.Issue{}, db.Event{}, err
		}
		if err := enqueueIssueStatusIntentTx(ctx, tx, event, params.Source); err != nil {
			return db.Issue{}, db.Event{}, err
		}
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
	sourceTarget string,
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
	payload, err = db.WithImportStatusTarget(payload, sourceTarget)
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
	if sourceTarget != "" {
		if err := enqueueIssueStatusIntentTx(ctx, tx, event, params.Source); err != nil {
			return db.Issue{}, db.Event{}, err
		}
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
	sourceTarget string,
) (db.Issue, db.Event, error) {
	if _, err := tx.ExecContext(ctx,
		`UPDATE issues SET created_at=$1 WHERE id=$2`, formatStoredTime(item.CreatedAt), existing.ID); err != nil {
		return db.Issue{}, db.Event{}, fmt.Errorf("heal imported created_at: %w", mapSQLError(err, nil))
	}
	payload, err := db.ImportedCreatedAtHealedPayload(params.Source, item.ExternalID, existing, item)
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	payload, err = db.WithImportStatusTarget(payload, sourceTarget)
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
	if sourceTarget != "" {
		if err := enqueueIssueStatusIntentTx(ctx, tx, event, params.Source); err != nil {
			return db.Issue{}, db.Event{}, err
		}
	}
	healed, err := scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id=$1`, existing.ID))
	return healed, event, err
}
