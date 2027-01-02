package sqlitestore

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

// ImportBatch imports external issues atomically. Issues and comments are
// upserted through import_mappings; labels and links managed by this source are
// reconciled for newer or newly created rows. Providers may explicitly allow
// presentation labels to refresh at the latest observed source version.
func (d *Store) ImportBatch(ctx context.Context, p db.ImportBatchParams) (db.ImportBatchResult, []db.Event, error) {
	// Imported provider history belongs to its source, not the request that
	// triggered a foreground sync. The derived context retains cancellation.
	ctx = db.WithoutEventTeammate(ctx)
	return retryWrite2(ctx, d, func() (db.ImportBatchResult, []db.Event, error) {
		return d.importBatch(ctx, p)
	})
}

func (d *Store) importBatch(ctx context.Context, p db.ImportBatchParams) (db.ImportBatchResult, []db.Event, error) {
	if err := db.ValidateImportBatch(p); err != nil {
		return db.ImportBatchResult{}, nil, err
	}
	p.Items = normalizeImportTimes(p.Items)

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.ImportBatchResult{}, nil, fmt.Errorf("begin import: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var projectName, projectUID string
	if err := tx.QueryRowContext(ctx,
		`SELECT name, uid FROM projects WHERE id = ? AND deleted_at IS NULL`, p.ProjectID).
		Scan(&projectName, &projectUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return db.ImportBatchResult{}, nil, db.ErrNotFound
		}
		return db.ImportBatchResult{}, nil, fmt.Errorf("lookup import project: %w", err)
	}
	if err := ensureProjectWritableTx(ctx, tx, p.ProjectID); err != nil {
		return db.ImportBatchResult{}, nil, err
	}
	if err := publications.EnsureImportAllowed(ctx, tx, projectUID, p.Source); err != nil {
		return db.ImportBatchResult{}, nil, err
	}
	if err := validateIssueSyncImportGuardTx(ctx, tx, p); err != nil {
		return db.ImportBatchResult{}, nil, err
	}
	p, err = d.normalizeBoundFederationImportActorTx(ctx, tx, p)
	if err != nil {
		return db.ImportBatchResult{}, nil, err
	}

	result := db.ImportBatchResult{Source: p.Source, Items: make([]db.ImportItemResult, 0, len(p.Items)), Errors: []string{}}
	events := []db.Event{}
	states := make(map[string]*importIssueState, len(p.Items))
	bumpedRevisions := map[int64]struct{}{}
	pendingRevisions := map[int64]struct{}{}

	for _, item := range p.Items {
		var datePatch db.PatchIssueMetadataIn
		state, evt, err := d.importIssue(ctx, tx, p, item, projectName, projectUID, &datePatch)
		if err != nil {
			return db.ImportBatchResult{}, nil, err
		}
		if evt != nil {
			events = append(events, *evt)
			if state.finished {
				generated, err := d.advanceRecurrenceTx(ctx, tx, state.issue, p.Actor, evt.ID)
				if err != nil {
					return db.ImportBatchResult{}, nil, err
				}
				events = append(events, generated...)
			}
		}
		// Apply dates last so the row and replay agree on updated_at.
		if len(datePatch.Patch) > 0 {
			out, err := d.patchIssueMetadataTx(ctx, tx, datePatch)
			if err != nil {
				return db.ImportBatchResult{}, nil, err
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
		switch {
		case state.created:
			result.Created++
		case state.sourceNewer, state.healed, state.presentationUpdated:
			result.Updated++
		default:
			result.Unchanged++
		}
		status := "unchanged"
		if state.created {
			status = "created"
		} else if state.sourceNewer || state.healed || state.presentationUpdated {
			status = "updated"
		}
		result.Items = append(result.Items, db.ImportItemResult{ExternalID: item.ExternalID, IssueShortID: state.issue.ShortID, Status: status})
	}

	for _, item := range p.Items {
		state := states[item.ExternalID]
		// Defensive: the first loop populates an entry per item so this
		// lookup always hits, but nilaway can't infer that — skip
		// rather than deref a nil *importIssueState if the invariant
		// ever drifts.
		if state == nil {
			continue
		}
		commentEvents, n, err := d.importComments(ctx, tx, p, state.issue, item, projectName)
		if err != nil {
			return db.ImportBatchResult{}, nil, err
		}
		events = append(events, commentEvents...)
		result.Comments += n
		if filter, reconcile := db.ImportLabelReconcileFilter(p, item, state.created, state.sourceNewer, state.sourceCurrent, state.changedLabels); reconcile {
			labelEvents, err := d.reconcileImportLabels(ctx, tx, p, state.issue, item, projectName, filter)
			if err != nil {
				return db.ImportBatchResult{}, nil, err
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
	for i, item := range p.Items {
		state := states[item.ExternalID]
		if state == nil {
			continue
		}
		linkTypeFilter, reconcileLinks := db.ImportLinkReconcileFilter(p, item, state.created, state.sourceNewer, state.sourceCurrent)
		if !reconcileLinks {
			continue
		}
		linkEvents, plan, err := d.pruneImportLinks(ctx, tx, p, state.issue, item, states, projectName, linkTypeFilter)
		if err != nil {
			return db.ImportBatchResult{}, nil, err
		}
		recordLinkEvents(linkEvents)
		linkPlans = append(linkPlans, plannedLinks{index: i, state: state, item: item, plan: plan})
	}
	for _, planned := range linkPlans {
		linkEvents, n, skipped, err := d.addImportLinks(ctx, tx, p, planned.state.issue, planned.item, states, projectName, planned.plan)
		if err != nil {
			return db.ImportBatchResult{}, nil, err
		}
		recordLinkEvents(linkEvents)
		result.Links += n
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
			return db.ImportBatchResult{}, nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return db.ImportBatchResult{}, nil, fmt.Errorf("commit import: %w", err)
	}
	return result, events, nil
}

// normalizeImportTimes gives the SQLite driver UTC values for imported issue
// timestamps. Its default time.Time encoding includes a numeric offset and a
// zone abbreviation; keeping imported values in UTC preserves their instant
// while making the stored form consistent with other SQLite writes.
func normalizeImportTimes(items []db.ImportItem) []db.ImportItem {
	if items == nil {
		return nil
	}
	normalized := append([]db.ImportItem(nil), items...)
	for i := range normalized {
		item := &normalized[i]
		item.CreatedAt = item.CreatedAt.UTC()
		item.UpdatedAt = item.UpdatedAt.UTC()
		if item.ClosedAt != nil {
			closedAt := item.ClosedAt.UTC()
			item.ClosedAt = &closedAt
		}
		if len(item.Comments) > 0 {
			item.Comments = append([]db.ImportComment(nil), item.Comments...)
			for j := range item.Comments {
				item.Comments[j].CreatedAt = item.Comments[j].CreatedAt.UTC()
			}
		}
	}
	return normalized
}

func validateIssueSyncImportGuardTx(ctx context.Context, tx *sql.Tx, p db.ImportBatchParams) error {
	if p.IssueSyncGuard == nil {
		return nil
	}
	g := p.IssueSyncGuard
	provider := strings.TrimSpace(g.Provider)
	if g.BindingID <= 0 || provider == "" || g.StartedAt.IsZero() {
		return fmt.Errorf("%w: invalid issue sync import guard", db.ErrImportValidation)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE issue_sync_status SET binding_id = binding_id WHERE binding_id = ?`,
		g.BindingID); err != nil {
		return fmt.Errorf("lock issue sync import guard: %w", err)
	}
	if err := rejectFederationSpokeIssueSyncProject(ctx, tx, p.ProjectID); err != nil {
		return err
	}
	var id int64
	err := tx.QueryRowContext(ctx, `
		SELECT b.id
		  FROM issue_sync_bindings b
		  JOIN issue_sync_status s ON s.binding_id = b.id
		  JOIN projects p ON p.id = b.project_id
		 WHERE b.id = ?
		   AND b.project_id = ?
		   AND b.provider = ?
		   AND b.enabled = 1
		   AND p.deleted_at IS NULL
		   AND s.sync_started_at = ?`,
		g.BindingID, p.ProjectID, provider, g.StartedAt.UTC().Format(sqliteTimeFormat)).
		Scan(&id)
	if err == nil {
		if g.BindingUpdatedAt != nil {
			binding, err := issueSyncBindingByID(ctx, tx, g.BindingID)
			if err != nil {
				return err
			}
			if !binding.UpdatedAt.Equal(*g.BindingUpdatedAt) {
				return db.ErrIssueSyncBindingChanged
			}
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check issue sync import guard: %w", err)
	}
	binding, bindingErr := issueSyncBindingByID(ctx, tx, g.BindingID)
	if errors.Is(bindingErr, db.ErrNotFound) {
		return db.ErrIssueSyncNotEnabled
	}
	if bindingErr != nil {
		return bindingErr
	}
	if binding.ProjectID != p.ProjectID || binding.Provider != provider || !binding.Enabled {
		return db.ErrIssueSyncNotEnabled
	}
	return db.ErrIssueSyncAlreadyRunning
}

func (d *Store) normalizeBoundFederationImportActorTx(ctx context.Context, tx *sql.Tx, p db.ImportBatchParams) (db.ImportBatchParams, error) {
	actor, ok, err := d.boundFederationActorTx(ctx, tx, p.ProjectID)
	if err != nil || !ok {
		return p, err
	}
	p.Actor = actor
	p.Items = append([]db.ImportItem(nil), p.Items...)
	for i := range p.Items {
		p.Items[i].Author = actor
		if len(p.Items[i].Comments) == 0 {
			continue
		}
		p.Items[i].Comments = append([]db.ImportComment(nil), p.Items[i].Comments...)
		for j := range p.Items[i].Comments {
			p.Items[i].Comments[j].Author = actor
		}
	}
	return p, nil
}

func acknowledgeImportStatusObservationTx(
	ctx context.Context,
	tx *sql.Tx,
	batch db.ImportBatchParams,
	mappingID int64,
	incoming db.IssueStatusObservation,
) (db.ImportStatusPlan, error) {
	var raw, observedAt *string
	if err := tx.QueryRowContext(ctx, `SELECT observed_status,CAST(observed_status_at AS TEXT) FROM import_mappings WHERE id=?`, mappingID).Scan(&raw, &observedAt); err != nil {
		return db.ImportStatusPlan{}, fmt.Errorf("load import status observation: %w", err)
	}
	state, err := db.DecodeIssueStatusColumns(raw, observedAt, nil, nil)
	if err != nil {
		return db.ImportStatusPlan{}, err
	}
	plan, err := batch.PlanImportStatusObservation(state.Observed, &incoming)
	if err != nil || !plan.Save {
		return db.ImportStatusPlan{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE import_mappings SET observed_status=$1,observed_status_at=$2,
 pending_event_uid=CASE WHEN $3 AND EXISTS (SELECT 1 FROM events WHERE uid=import_mappings.pending_event_uid AND type='issue.closed') THEN NULL ELSE pending_event_uid END
 WHERE id=$4`, incoming.Raw, incoming.Version.UTC().Format(time.RFC3339Nano), plan.ClearClose, mappingID); err != nil {
		return db.ImportStatusPlan{}, fmt.Errorf("save import status observation: %w", err)
	}
	return plan, nil
}

// importTarget loads a mapped issue and its last reopen time when needed, zero if it was never reopened.
func importTarget(ctx context.Context, tx *sql.Tx, issueID int64, needReopen bool) (db.Issue, time.Time, error) {
	issue, err := lookupIssueByIDTxIncludingDeleted(ctx, tx, issueID)
	if err != nil || !needReopen {
		return issue, time.Time{}, err
	}
	var reopenedAt time.Time
	err = tx.QueryRowContext(ctx, `SELECT created_at FROM events WHERE issue_uid = ? AND type = 'issue.reopened' ORDER BY created_at DESC LIMIT 1`, issue.UID).Scan(&reopenedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return db.Issue{}, time.Time{}, fmt.Errorf("load last reopen: %w", err)
	}
	return issue, reopenedAt, nil
}

func (d *Store) importIssue(ctx context.Context, tx *sql.Tx, p db.ImportBatchParams, item db.ImportItem, projectName, projectUID string, datePatch *db.PatchIssueMetadataIn) (*importIssueState, *db.Event, error) {
	mapping, found, err := adoptImportMapping(ctx, tx, p.ProjectID, p.Source, "issue", item.ExternalID, item.LegacyExternalIDs)
	if err != nil {
		return nil, nil, err
	}
	presentationLabels, observedPresentation := p.ReconcileLabelsForUnchanged[item.ExternalID]
	incoming := db.SnapshotImport(p, item)
	if !found {
		issue, evt, err := d.insertImportedIssue(ctx, tx, p, item, projectName, projectUID)
		if err != nil {
			return nil, nil, err
		}
		createdMapping, err := upsertImportMapping(ctx, tx, db.ImportMappingParams{Source: p.Source, ExternalID: item.ExternalID, ObjectType: "issue", ProjectID: p.ProjectID, IssueID: &issue.ID, SourceSnapshot: incoming, SourceUpdatedAt: &item.UpdatedAt})
		if err != nil {
			return nil, nil, err
		}
		if observation, ok := p.ImportStatusObservations[item.ExternalID]; ok {
			if _, err := acknowledgeImportStatusObservationTx(ctx, tx, p, createdMapping.ID, observation); err != nil {
				return nil, nil, err
			}
		}
		return &importIssueState{item: item, issue: issue, created: true, sourceNewer: true}, &evt, nil
	}
	if mapping.IssueID == nil {
		return nil, nil, fmt.Errorf("%w: issue mapping missing issue_id", db.ErrNotFound)
	}
	existing, reopenedAt, err := importTarget(ctx, tx, *mapping.IssueID, db.ImportNeedsReopenTime(mapping, item, incoming))
	if err != nil {
		return nil, nil, err
	}
	if patch, snapshot := db.ImportedDates(mapping, existing, item); snapshot != nil {
		*datePatch = db.PatchIssueMetadataIn{IssueID: existing.ID, Actor: p.Actor, Patch: patch}
		// Leave the source version for content reconciliation below.
		mapping, err = upsertImportMapping(ctx, tx, db.ImportMappingParams{
			ProjectID: p.ProjectID, Source: p.Source, ObjectType: "issue", ExternalID: item.ExternalID,
			IssueID: mapping.IssueID, SourceUpdatedAt: mapping.SourceUpdatedAt, SourceSnapshot: snapshot,
		})
		if err != nil {
			return nil, nil, err
		}
	}

	var statusPlan db.ImportStatusPlan
	observation, hasStatusObservation := p.ImportStatusObservations[item.ExternalID]
	if p.ManageStatusSeparately && !hasStatusObservation {
		item.Status, item.ClosedReason, item.ClosedAt = existing.Status, existing.ClosedReason, existing.ClosedAt
	}
	if hasStatusObservation {
		statusPlan, err = acknowledgeImportStatusObservationTx(ctx, tx, p, mapping.ID, observation)
		if err != nil {
			return nil, nil, err
		}
		item.OccurrenceMoved = statusPlan.ClearClose
		if db.ImportKeepsNativeWorkflow(existing, item, statusPlan.Apply) {
			item.Status, item.ClosedReason, item.ClosedAt = existing.Status, existing.ClosedReason, existing.ClosedAt
		}
	}
	sourceCurrent := db.ImportSourceCurrent(mapping.SourceUpdatedAt, item.UpdatedAt)
	// Keep older observations from gaining current-version label authority on
	// their next replay. The source timestamp is independent of local edits.
	sourceBehind := mapping.SourceUpdatedAt != nil && mapping.SourceUpdatedAt.After(item.UpdatedAt)
	sourceUpdatedAt := item.UpdatedAt
	if mapping.SourceUpdatedAt != nil && (sourceBehind || ((p.ReconcileLabelsForUnchanged != nil || p.ReconcileStatusForUnchanged) &&
		(mapping.SourceUpdatedAt.After(sourceUpdatedAt) || (p.ReconcileLabelsForUnchanged != nil && !observedPresentation)))) {
		sourceUpdatedAt = *mapping.SourceUpdatedAt
	}
	record := db.ImportBaseline(mapping, item, incoming)
	updateMapping := func(issueID int64) error {
		params := db.ImportMappingParams{Source: p.Source, ExternalID: item.ExternalID, ObjectType: "issue", ProjectID: p.ProjectID, IssueID: &issueID, SourceSnapshot: record, SourceUpdatedAt: &sourceUpdatedAt}
		if mapping.IssueID != nil && *mapping.IssueID == issueID && mapping.CommentID == nil && mapping.LinkID == nil && mapping.Label == nil &&
			mapping.SourceUpdatedAt != nil && mapping.SourceUpdatedAt.Equal(sourceUpdatedAt) && record == nil {
			return validateImportMappingAccess(ctx, tx, params, false)
		}
		_, err := upsertImportMapping(ctx, tx, params)
		return err
	}
	if db.ImportAppliesStatusOnly(statusPlan, mapping, existing, item, incoming) {
		updated, evt, err := d.updateImportedIssue(ctx, tx, p, db.ImportedStatusOnlyItem(existing, item), existing, projectName)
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
		return &importIssueState{item: item, issue: updated, recorded: mapping.SourceSnapshot, presentationUpdated: true, sourceCurrent: sourceCurrent, revisionBumped: updated.Revision != existing.Revision, finished: db.ImportFinishedIssue(existing, updated)}, &evt, nil
	}
	if content, newer := db.ImportedContent(p, mapping, existing, item, incoming, reopenedAt); newer {
		record = incoming
		updated, evt, err := d.updateImportedIssue(ctx, tx, p, content, existing, projectName)
		if err != nil {
			return nil, nil, err
		}
		err = updateMapping(updated.ID)
		if err != nil {
			return nil, nil, err
		}
		return &importIssueState{item: item, issue: updated, recorded: mapping.SourceSnapshot, sourceNewer: true, revisionBumped: updated.Revision != existing.Revision, finished: db.ImportFinishedIssue(existing, updated), changedLabels: db.ImportChangedLabels(mapping.SourceSnapshot, incoming, presentationLabels)}, &evt, nil
	}
	if db.ImportOwnsSameSourceVersionStatus(p, mapping, existing, item, reopenedAt) {
		updated, evt, err := d.updateImportedIssue(ctx, tx, p, db.ImportedStatusOnlyItem(existing, item), existing, projectName)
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
		return &importIssueState{item: item, issue: updated, recorded: mapping.SourceSnapshot, presentationUpdated: true, sourceCurrent: sourceCurrent, revisionBumped: updated.Revision != existing.Revision, finished: db.ImportFinishedIssue(existing, updated)}, &evt, nil
	}
	// The source is not newer overall, but a corrected earlier created_at must
	// still heal a row whose stored created_at was synthesized late by an older
	// sync (and may have left created_at after closed_at). Heal created_at only,
	// without overwriting other fields from this stale source item.
	if item.CreatedAt.Before(existing.CreatedAt) {
		healed, evt, err := d.healImportedCreatedAt(ctx, tx, p, item, existing, projectName)
		if err != nil {
			return nil, nil, err
		}
		err = updateMapping(healed.ID)
		if err != nil {
			return nil, nil, err
		}
		return &importIssueState{item: item, issue: healed, recorded: mapping.SourceSnapshot, healed: true, sourceCurrent: sourceCurrent}, &evt, nil
	}
	if db.ImportPresentationTitle(mapping, existing, item, incoming) {
		if record == nil {
			record = mapping.SourceSnapshot.WithPresentationTitle(item.Title)
		}
		updated, evt, err := d.updateImportedPresentationTitle(ctx, tx, p, item, existing, projectName)
		if err != nil {
			return nil, nil, err
		}
		err = updateMapping(updated.ID)
		if err != nil {
			return nil, nil, err
		}
		return &importIssueState{item: item, issue: updated, recorded: mapping.SourceSnapshot, presentationUpdated: true, sourceCurrent: sourceCurrent}, &evt, nil
	}
	err = updateMapping(existing.ID)
	if err != nil {
		return nil, nil, err
	}
	return &importIssueState{item: item, issue: existing, recorded: mapping.SourceSnapshot, sourceCurrent: sourceCurrent}, nil, nil
}

func (d *Store) insertImportedIssue(ctx context.Context, tx *sql.Tx, p db.ImportBatchParams, item db.ImportItem, projectName, projectUID string) (db.Issue, db.Event, error) {
	// Validate project exists and is not archived.
	var exists int
	if err := tx.QueryRowContext(ctx,
		`SELECT 1 FROM projects WHERE id = ? AND deleted_at IS NULL`, p.ProjectID).
		Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return db.Issue{}, db.Event{}, db.ErrNotFound
		}
		return db.Issue{}, db.Event{}, fmt.Errorf("check project: %w", err)
	}
	dates, err := composeCreateMetadata(item.ImportDateMetadata())
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	issueUID, err := katauid.New()
	if err != nil {
		return db.Issue{}, db.Event{}, fmt.Errorf("generate issue uid: %w", err)
	}
	shortID, err := assignShortID(ctx, tx, p.ProjectID, issueUID)
	if err != nil {
		return db.Issue{}, db.Event{}, fmt.Errorf("assign import short_id: %w", err)
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO issues(uid, project_id, short_id, title, body, status, closed_reason, owner, author, created_at, updated_at, closed_at, priority, metadata)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		issueUID, p.ProjectID, shortID, item.Title, item.Body, item.Status, item.ClosedReason, db.NormalizeImportOwner(item.Owner), item.Author, item.CreatedAt, item.UpdatedAt, item.ClosedAt, item.Priority, string(dates))
	if err != nil {
		return db.Issue{}, db.Event{}, fmt.Errorf("insert imported issue: %w", err)
	}
	issueID, err := res.LastInsertId()
	if err != nil {
		return db.Issue{}, db.Event{}, fmt.Errorf("last issue id: %w", err)
	}
	payload, err := buildIssueCreatedPayload(db.IssueDocumentPayload{
		UID:          issueUID,
		ShortID:      shortID,
		Title:        item.Title,
		Body:         item.Body,
		Author:       item.Author,
		Owner:        db.NormalizeImportOwner(item.Owner),
		Priority:     item.Priority,
		Status:       item.Status,
		ClosedReason: item.ClosedReason,
		ClosedAt:     formatOptionalSQLiteTime(item.ClosedAt),
		Metadata:     dates,
		CreatedAt:    item.CreatedAt.UTC().Format(sqliteTimeFormat),
		UpdatedAt:    item.UpdatedAt.UTC().Format(sqliteTimeFormat),
		Source:       p.Source,
		ExternalID:   item.ExternalID,
	})
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	evt, err := d.insertEventTx(ctx, tx, eventInsert{ProjectID: p.ProjectID, ProjectUID: projectUID, ProjectName: projectName, IssueID: &issueID, IssueUID: &issueUID, Type: "issue.created", Actor: p.Actor, Payload: payload})
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	issue, err := scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id = ?`, issueID))
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	return issue, evt, nil
}

func (d *Store) updateImportedIssue(ctx context.Context, tx *sql.Tx, p db.ImportBatchParams, item db.ImportItem, existing db.Issue, projectName string) (db.Issue, db.Event, error) {
	if err := rejectExternalRootContentMutationTx(ctx, tx, existing.ID, item.Title != existing.Title || item.Body != existing.Body); err != nil {
		return db.Issue{}, db.Event{}, err
	}
	// created_at only ever moves earlier. A corrected source timestamp heals
	// rows whose stored created_at was synthesized late by an older sync (and
	// could otherwise outrun a freshly written closed_at); a later synthetic
	// value never pushes the genuine creation time forward.
	createdAt := existing.CreatedAt
	if item.CreatedAt.Before(createdAt) {
		createdAt = item.CreatedAt
	}
	// Bump content_revision only when the embeddable text actually changes,
	// mirroring editIssue. The fragment is a fixed literal with no bound
	// value, so it never widens the args list. See docs/design/semantic-search.md.
	bump := ""
	if item.Title != existing.Title || item.Body != existing.Body {
		bump = `, content_revision = content_revision + 1`
	}
	owner := db.NormalizeImportOwner(item.Owner)
	if item.Status != existing.Status || !ownerEqual(owner, existing.Owner) || !priorityEqual(item.Priority, existing.Priority) || ((item.ClearAssignmentExpiry || item.Status == "closed") && existing.AssignmentExpiresOn != nil) {
		bump += `, revision = revision + 1`
	}
	// A new source assignment can make the current claimant permanent
	// even when the owner name stays the same.
	_, err := tx.ExecContext(ctx, `UPDATE issues
		SET title = ?, body = ?, status = ?, closed_reason = ?, owner = ?,
		    assignment_expires_on = CASE WHEN owner IS NOT ? OR ? = 'closed' OR ? THEN NULL ELSE assignment_expires_on END,
		    created_at = ?, updated_at = ?, closed_at = ?, priority = ?`+bump+`
		WHERE id = ?`, item.Title, item.Body, item.Status, item.ClosedReason, owner, owner, item.Status, item.ClearAssignmentExpiry, createdAt, item.UpdatedAt, item.ClosedAt, item.Priority, existing.ID)
	if err != nil {
		return db.Issue{}, db.Event{}, fmt.Errorf("update imported issue: %w", err)
	}
	payload, err := db.ImportedIssueUpdatedPayload(p.Source, item.ExternalID, existing, item)
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	evt, err := d.insertEventTx(ctx, tx, eventInsert{ProjectID: p.ProjectID, ProjectName: projectName, IssueID: &existing.ID, Type: "issue.updated", Actor: p.Actor, Payload: payload})
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	updated, err := scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id = ?`, existing.ID))
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	return updated, evt, nil
}

func (d *Store) updateImportedPresentationTitle(ctx context.Context, tx *sql.Tx, p db.ImportBatchParams, item db.ImportItem, existing db.Issue, projectName string) (db.Issue, db.Event, error) {
	if err := rejectExternalRootContentMutationTx(ctx, tx, existing.ID, item.Title != existing.Title); err != nil {
		return db.Issue{}, db.Event{}, err
	}
	_, err := tx.ExecContext(ctx, `UPDATE issues SET title = ?, content_revision = content_revision + 1 WHERE id = ?`, item.Title, existing.ID)
	if err != nil {
		return db.Issue{}, db.Event{}, fmt.Errorf("update imported title: %w", err)
	}
	payload, err := db.ImportedPresentationTitlePayload(p.Source, item.ExternalID, existing, item)
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	evt, err := d.insertEventTx(ctx, tx, eventInsert{ProjectID: p.ProjectID, ProjectName: projectName, IssueID: &existing.ID, Type: "issue.updated", Actor: p.Actor, Payload: payload})
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	updated, err := scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id = ?`, existing.ID))
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	return updated, evt, nil
}

// healImportedCreatedAt repairs a row whose stored created_at is later than the
// corrected source timestamp, without touching any other field. It emits an
// issue.updated event carrying only created_at so event-folded and federated
// projections heal the same way the local row does.
func (d *Store) healImportedCreatedAt(ctx context.Context, tx *sql.Tx, p db.ImportBatchParams, item db.ImportItem, existing db.Issue, projectName string) (db.Issue, db.Event, error) {
	_, err := tx.ExecContext(ctx, `UPDATE issues SET created_at = ? WHERE id = ?`, item.CreatedAt, existing.ID)
	if err != nil {
		return db.Issue{}, db.Event{}, fmt.Errorf("heal imported created_at: %w", err)
	}
	payload, err := db.ImportedCreatedAtHealedPayload(p.Source, item.ExternalID, existing, item)
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	evt, err := d.insertEventTx(ctx, tx, eventInsert{ProjectID: p.ProjectID, ProjectName: projectName, IssueID: &existing.ID, Type: "issue.updated", Actor: p.Actor, Payload: payload})
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	healed, err := scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id = ?`, existing.ID))
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	return healed, evt, nil
}

func (d *Store) importComments(ctx context.Context, tx *sql.Tx, p db.ImportBatchParams, issue db.Issue, item db.ImportItem, projectName string) ([]db.Event, int, error) {
	events := []db.Event{}
	created := 0
	for _, c := range item.Comments {
		mapping, found, err := adoptImportMapping(ctx, tx, p.ProjectID, p.Source, "comment", c.ExternalID, c.LegacyExternalIDs)
		if err != nil {
			return nil, 0, err
		}
		if found {
			if mapping.IssueID != nil && *mapping.IssueID != issue.ID {
				return nil, 0, fmt.Errorf("%w: comment %q is mapped to a different issue", db.ErrImportValidation, c.ExternalID)
			}
			continue
		}
		commentUID, err := katauid.New()
		if err != nil {
			return nil, 0, fmt.Errorf("generate imported comment uid: %w", err)
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO comments(uid, issue_id, author, body, created_at) VALUES(?, ?, ?, ?, ?)`,
			commentUID, issue.ID, c.Author, c.Body, c.CreatedAt.UTC().Format(sqliteCommentTimeFormat))
		if err != nil {
			return nil, 0, fmt.Errorf("insert imported comment: %w", err)
		}
		commentID, err := res.LastInsertId()
		if err != nil {
			return nil, 0, fmt.Errorf("last comment id: %w", err)
		}
		_, err = upsertImportMapping(ctx, tx, db.ImportMappingParams{Source: p.Source, ExternalID: c.ExternalID, ObjectType: "comment", ProjectID: p.ProjectID, IssueID: &issue.ID, CommentID: &commentID})
		if err != nil {
			return nil, 0, err
		}
		payload, err := json.Marshal(map[string]any{
			"comment_uid":         commentUID,
			"author":              c.Author,
			"body":                c.Body,
			"created_at":          c.CreatedAt.UTC().Format(sqliteCommentTimeFormat),
			"source":              p.Source,
			"external_id":         item.ExternalID,
			"comment_external_id": c.ExternalID,
		})
		if err != nil {
			return nil, 0, fmt.Errorf("marshal import comment payload: %w", err)
		}
		evt, err := d.insertEventTx(ctx, tx, eventInsert{ProjectID: p.ProjectID, ProjectName: projectName, IssueID: &issue.ID, Type: "issue.commented", Actor: p.Actor, Payload: string(payload)})
		if err != nil {
			return nil, 0, err
		}
		events = append(events, evt)
		created++
	}
	return events, created, nil
}

func (d *Store) reconcileImportLabels(ctx context.Context, tx *sql.Tx, p db.ImportBatchParams, issue db.Issue, item db.ImportItem, projectName string, labelFilter map[string]bool) ([]db.Event, error) {
	events := []db.Event{}
	desired := map[string]string{}
	for _, label := range dedupeStrings(item.Labels) {
		if !db.ImportLabelAllowed(labelFilter, label) {
			continue
		}
		desired[label] = db.ImportLabelExternalID(item.ExternalID, label)
	}

	rows, err := tx.QueryContext(ctx, `SELECT id, external_id, label, source_updated_at, comment_id, link_id FROM import_mappings WHERE project_id = ? AND source = ? AND object_type = 'label' AND issue_id = ?`, p.ProjectID, p.Source, issue.ID)
	if err != nil {
		return nil, fmt.Errorf("list source labels: %w", err)
	}
	defer func() { _ = rows.Close() }()
	type labelMapping struct {
		externalID        string
		sourceUpdatedAt   sql.NullTime
		commentID, linkID sql.NullInt64
	}
	existingMappings := map[string]labelMapping{}
	for rows.Next() {
		var id int64
		var externalID string
		var label sql.NullString
		var sourceUpdatedAt sql.NullTime
		var commentID, linkID sql.NullInt64
		if err := rows.Scan(&id, &externalID, &label, &sourceUpdatedAt, &commentID, &linkID); err != nil {
			return nil, fmt.Errorf("scan source label mapping: %w", err)
		}
		if labelFilter != nil && (!label.Valid || !db.ImportLabelAllowed(labelFilter, label.String)) {
			continue
		}
		if label.Valid {
			existingMappings[label.String] = labelMapping{externalID: externalID, sourceUpdatedAt: sourceUpdatedAt, commentID: commentID, linkID: linkID}
		}
		if !label.Valid || desired[label.String] != externalID {
			if label.Valid {
				if _, err := tx.ExecContext(ctx, `DELETE FROM issue_labels WHERE issue_id = ? AND label = ?`, issue.ID, label.String); err != nil {
					return nil, fmt.Errorf("delete source label: %w", err)
				}
				evt, err := d.insertLabelEvent(ctx, tx, p, issue, projectName, item.ExternalID, "issue.unlabeled", label.String, item.UpdatedAt)
				if err != nil {
					return nil, err
				}
				events = append(events, evt)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM import_mappings WHERE id = ?`, id); err != nil {
				return nil, fmt.Errorf("delete source label mapping: %w", err)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for label, externalID := range desired {
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO issue_labels(issue_id, label, author, created_at) VALUES(?, ?, ?, ?)`, issue.ID, label, p.Actor, item.CreatedAt)
		if err != nil {
			return nil, classifyLabelInsertError(err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("label rows affected: %w", err)
		}
		mapping, ok := existingMappings[label]
		unchanged := ok && mapping.externalID == externalID && !mapping.commentID.Valid && !mapping.linkID.Valid && mapping.sourceUpdatedAt.Valid && mapping.sourceUpdatedAt.Time.Equal(item.UpdatedAt)
		if (ok || affected > 0) && !unchanged {
			_, err = upsertImportMapping(ctx, tx, db.ImportMappingParams{Source: p.Source, ExternalID: externalID, ObjectType: "label", ProjectID: p.ProjectID, IssueID: &issue.ID, Label: &label, SourceUpdatedAt: &item.UpdatedAt})
			if err != nil {
				return nil, err
			}
		}
		if affected > 0 {
			evt, err := d.insertLabelEvent(ctx, tx, p, issue, projectName, item.ExternalID, "issue.labeled", label, item.UpdatedAt)
			if err != nil {
				return nil, err
			}
			events = append(events, evt)
		}
	}
	return events, nil
}

func (d *Store) insertLabelEvent(ctx context.Context, tx *sql.Tx, p db.ImportBatchParams, issue db.Issue, projectName, itemExternalID, eventType, label string, updatedAt time.Time) (db.Event, error) {
	payload, err := json.Marshal(map[string]any{
		"issue_uid":   issue.UID,
		"source":      p.Source,
		"external_id": db.ImportLabelExternalID(itemExternalID, label),
		"label":       label,
		"updated_at":  updatedAt.UTC().Format(sqliteTimeFormat),
	})
	if err != nil {
		return db.Event{}, fmt.Errorf("marshal label payload: %w", err)
	}
	return d.insertEventTx(ctx, tx, eventInsert{ProjectID: p.ProjectID, ProjectName: projectName, IssueID: &issue.ID, Type: eventType, Actor: p.Actor, Payload: string(payload)})
}

// importLinkPlan carries one item's wanted links from pruneImportLinks to
// addImportLinks. ImportBatch prunes every item before it adds any link, so a
// batch that moves a parent link between items (A under C, and C no longer
// under A) is judged on its end state, not on the order of its items.
type importLinkPlan struct {
	desired map[string]db.ImportLink
	mapped  map[string]int64
}

// pruneImportLinks removes an item's imported links that its source no longer
// lists, and returns the links still to add.
func (d *Store) pruneImportLinks(ctx context.Context, tx *sql.Tx, p db.ImportBatchParams, issue db.Issue, item db.ImportItem, states map[string]*importIssueState, projectName string, linkTypeFilter map[string]bool) ([]db.Event, importLinkPlan, error) {
	state := states[item.ExternalID]
	if state == nil {
		return nil, importLinkPlan{}, fmt.Errorf("import item %q has no issue", item.ExternalID)
	}
	events := []db.Event{}
	desired := map[string]db.ImportLink{}
	for _, l := range item.Links {
		if !db.ImportLinkTypeAllowed(linkTypeFilter, l.Type) {
			continue
		}
		desired[db.ImportLinkExternalID(item.ExternalID, l)] = l
	}

	rows, err := tx.QueryContext(ctx, `SELECT id, external_id, link_id FROM import_mappings WHERE project_id = ? AND source = ? AND object_type = 'link' AND issue_id = ?`, p.ProjectID, p.Source, issue.ID)
	if err != nil {
		return nil, importLinkPlan{}, fmt.Errorf("list source links: %w", err)
	}
	type sourceLinkMapping struct {
		id         int64
		externalID string
		linkID     sql.NullInt64
	}
	var sourceMappings []sourceLinkMapping
	for rows.Next() {
		var m sourceLinkMapping
		if err := rows.Scan(&m.id, &m.externalID, &m.linkID); err != nil {
			_ = rows.Close()
			return nil, importLinkPlan{}, fmt.Errorf("scan source link mapping: %w", err)
		}
		sourceMappings = append(sourceMappings, m)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, importLinkPlan{}, err
	}
	if err := rows.Close(); err != nil {
		return nil, importLinkPlan{}, err
	}

	peerItem := func(target string) (db.ImportItem, bool) {
		peer := states[target]
		if peer == nil {
			return db.ImportItem{}, false
		}
		return peer.item, peer.sourceCurrent || peer.sourceNewer
	}
	mappedLinks := map[string]int64{}
	for _, m := range sourceMappings {
		if importLink, keep := desired[m.externalID]; keep {
			if m.linkID.Valid {
				matches, err := importLinkMappingMatches(ctx, tx, p, issue, importLink, states, m.linkID.Int64)
				if err != nil {
					return nil, importLinkPlan{}, err
				}
				if matches {
					mappedLinks[m.externalID] = m.linkID.Int64
					continue
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM import_mappings WHERE id = ?`, m.id); err != nil {
				return nil, importLinkPlan{}, fmt.Errorf("delete stale source link mapping: %w", err)
			}
			continue
		}
		if !db.ImportLinkCanPrune(p.Source, state.sourceNewer, item.ExternalID, m.externalID, peerItem) {
			continue
		}
		if m.linkID.Valid {
			link, err := scanLink(tx.QueryRowContext(ctx, linkSelect+` WHERE id = ?`, m.linkID.Int64))
			if err == nil {
				if !db.ImportLinkTypeAllowed(linkTypeFilter, link.Type) {
					continue
				}
				if !db.ImportItemLinkTypeAuthoritative(item, link.Type) {
					continue
				}
				if err := checkLinkEndpointsProjectAccessTx(ctx, tx, link.FromIssueID, link.ToIssueID); err != nil {
					return nil, importLinkPlan{}, err
				}
				heirID, heirLinkID, kept := db.ImportRelatedLinkHeir(item.ExternalID, m.externalID, peerItem)
				heir := states[heirID]
				if kept && heir != nil {
					// The link can go to an issue that has moved away since.
					kept, err = importLinkMappingMatches(ctx, tx, p, heir.issue, db.ImportLink{Type: "related", TargetExternalID: item.ExternalID}, states, link.ID)
					if err != nil {
						return nil, importLinkPlan{}, err
					}
				}
				if kept && heir != nil {
					if _, err := tx.ExecContext(ctx, `DELETE FROM import_mappings WHERE id = ?`, m.id); err != nil {
						return nil, importLinkPlan{}, fmt.Errorf("hand over source link mapping: %w", err)
					}
					if _, err := upsertImportMapping(ctx, tx, db.ImportMappingParams{Source: p.Source, ExternalID: heirLinkID, ObjectType: "link", ProjectID: p.ProjectID, IssueID: &heir.issue.ID, LinkID: &link.ID, SourceUpdatedAt: &heir.item.UpdatedAt}); err != nil {
						return nil, importLinkPlan{}, err
					}
					continue
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM links WHERE id = ?`, link.ID); err != nil {
					return nil, importLinkPlan{}, fmt.Errorf("delete source link: %w", err)
				}
				evt, err := d.insertLinkEvent(ctx, tx, p, issue, projectName, "issue.unlinked", link, item.UpdatedAt)
				if err != nil {
					return nil, importLinkPlan{}, err
				}
				if link.Type == "blocks" && p.Source == "beads" {
					if state.prunedBlocks == nil {
						state.prunedBlocks = make(map[int64]bool)
					}
					state.prunedBlocks[link.ToIssueID] = true
				}
				events = append(events, evt)
			} else if !errors.Is(err, db.ErrNotFound) {
				return nil, importLinkPlan{}, err
			}
		} else if !db.ImportLinkMappingExternalIDAllowed(item.ExternalID, m.externalID, linkTypeFilter) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM import_mappings WHERE id = ?`, m.id); err != nil {
			return nil, importLinkPlan{}, fmt.Errorf("delete source link mapping: %w", err)
		}
	}
	return events, importLinkPlan{desired: desired, mapped: mappedLinks}, nil
}

// addImportLinks adds the links pruneImportLinks left to add. The returned
// string says which parent link was skipped to avoid a cycle, if any.
func (d *Store) addImportLinks(ctx context.Context, tx *sql.Tx, p db.ImportBatchParams, issue db.Issue, item db.ImportItem, states map[string]*importIssueState, projectName string, plan importLinkPlan) ([]db.Event, int, string, error) {
	state := states[item.ExternalID]
	if state == nil {
		return nil, 0, "", fmt.Errorf("import item %q has no issue", item.ExternalID)
	}
	events := []db.Event{}
	created := 0
	skipped := ""
	desired, mappedLinks := plan.desired, plan.mapped
	// Preserve export order when multiple links compete for the one parent slot.
	for _, importLink := range item.Links {
		externalID := db.ImportLinkExternalID(item.ExternalID, importLink)
		if _, ok := desired[externalID]; !ok {
			continue
		}
		delete(desired, externalID)
		if _, ok := mappedLinks[externalID]; ok {
			continue
		}
		if p.Source == "beads" && !state.created {
			peer := states[importLink.TargetExternalID]
			if peer == nil {
				peer = &importIssueState{}
			}
			if importLink.Type == "blocks" {
				if !peer.created && !state.recorded.AddsBlock(importLink.TargetExternalID, state.sourceNewer, state.sourceCurrent) {
					continue
				}
			} else if !state.sourceNewer && !peer.prunedBlocks[issue.ID] {
				// The old importer put the blocker on the opposite end of the link.
				continue
			}
		}
		fromID, toID, err := importLinkEndpoints(ctx, tx, p, issue, importLink, states)
		if err != nil {
			return nil, 0, "", err
		}
		if err := checkLinkEndpointsProjectAccessTx(ctx, tx, fromID, toID); err != nil {
			return nil, 0, "", err
		}
		if _, err := scanLink(tx.QueryRowContext(ctx, linkSelect+` WHERE from_issue_id = ? AND to_issue_id = ? AND type = ?`, fromID, toID, importLink.Type)); err == nil {
			continue
		} else if !errors.Is(err, db.ErrNotFound) {
			return nil, 0, "", err
		}
		if err := checkImportParentCycleTx(ctx, tx, importLink.Type, fromID, toID); errors.Is(err, db.ErrParentCycle) {
			if !p.PreserveLocalParentConflicts {
				return nil, 0, "", db.ImportParentCycleError(item, importLink)
			}
			parentShortID, _, err := issueIdentByID(ctx, tx, toID)
			if err != nil {
				return nil, 0, "", err
			}
			skipped = db.ImportParentCycleSkipReason(parentShortID)
			continue
		} else if err != nil {
			return nil, 0, "", err
		}
		createdAt := item.UpdatedAt
		if createdAt.IsZero() {
			createdAt = item.CreatedAt
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO links(from_issue_id, to_issue_id, from_issue_uid, to_issue_uid, type, author, created_at)
			VALUES(?, ?, (SELECT uid FROM issues WHERE id = ?), (SELECT uid FROM issues WHERE id = ?), ?, ?, ?)`,
			fromID, toID, fromID, toID, importLink.Type, p.Actor, createdAt)
		if err != nil {
			classified := classifyLinkInsertError(err)
			if errors.Is(classified, db.ErrParentAlreadySet) {
				if p.PreserveLocalParentConflicts {
					continue
				}
			}
			return nil, 0, "", classified
		}
		linkID, err := res.LastInsertId()
		if err != nil {
			return nil, 0, "", fmt.Errorf("last link id: %w", err)
		}
		_, err = upsertImportMapping(ctx, tx, db.ImportMappingParams{Source: p.Source, ExternalID: externalID, ObjectType: "link", ProjectID: p.ProjectID, IssueID: &issue.ID, LinkID: &linkID, SourceUpdatedAt: &item.UpdatedAt})
		if err != nil {
			return nil, 0, "", err
		}
		link, err := scanLink(tx.QueryRowContext(ctx, linkSelect+` WHERE id = ?`, linkID))
		if err != nil {
			return nil, 0, "", err
		}
		evt, err := d.insertLinkEvent(ctx, tx, p, issue, projectName, "issue.linked", link, item.UpdatedAt)
		if err != nil {
			return nil, 0, "", err
		}
		events = append(events, evt)
		created++
	}
	return events, created, skipped, nil
}

// checkImportParentCycleTx refuses an imported parent link that would close a
// parent cycle. A child that already has a parent is left to the insert,
// whose partial-parent UNIQUE index reports ErrParentAlreadySet; the caller
// may skip either under PreserveLocalParentConflicts. This keeps the
// PostgreSQL order: existing-parent conflict first, cycle check second.
func checkImportParentCycleTx(ctx context.Context, tx *sql.Tx, linkType string, fromID, toID int64) error {
	if linkType != "parent" {
		return nil
	}
	var currentParentID int64
	err := tx.QueryRowContext(ctx,
		`SELECT to_issue_id FROM links WHERE from_issue_id = ? AND type = 'parent'`, fromID).Scan(&currentParentID)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("lookup current parent: %w", err)
	}
	return assertNoParentCycleTx(ctx, tx, fromID, toID)
}

func (d *Store) insertLinkEvent(ctx context.Context, tx *sql.Tx, p db.ImportBatchParams, issue db.Issue, projectName, eventType string, link db.Link, updatedAt time.Time) (db.Event, error) {
	relatedID := link.ToIssueID
	if relatedID == issue.ID {
		relatedID = link.FromIssueID
	}
	toShortID, toUID, err := issueIdentByID(ctx, tx, relatedID)
	if err != nil {
		return db.Event{}, err
	}
	// from_uid / to_uid match the live link-event shape from
	// queries_links.go — without them, TUI SSE refresh paths that key
	// parent-pane invalidation on payload UIDs miss import-generated
	// updates.
	payload, err := json.Marshal(map[string]any{
		"source":        p.Source,
		"link_id":       link.ID,
		"type":          link.Type,
		"from_short_id": issue.ShortID,
		"from_uid":      issue.UID,
		"to_short_id":   toShortID,
		"to_uid":        toUID,
		"updated_at":    updatedAt.UTC().Format(sqliteTimeFormat),
	})
	if err != nil {
		return db.Event{}, fmt.Errorf("marshal link payload: %w", err)
	}
	return d.insertEventTx(ctx, tx, eventInsert{ProjectID: p.ProjectID, ProjectName: projectName, IssueID: &issue.ID, RelatedIssueID: &relatedID, Type: eventType, Actor: p.Actor, Payload: string(payload)})
}

// issueIdentByID returns the (short_id, uid) pair for an issue. Used by
// import path so link-event payloads carry the same identity pair the
// live daemon emits.
func issueIdentByID(ctx context.Context, tx *sql.Tx, issueID int64) (string, string, error) {
	var shortID, uid string
	if err := tx.QueryRowContext(ctx, `SELECT short_id, uid FROM issues WHERE id = ?`, issueID).Scan(&shortID, &uid); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", db.ErrNotFound
		}
		return "", "", fmt.Errorf("lookup issue ident: %w", err)
	}
	return shortID, uid, nil
}

func importLinkMappingMatches(ctx context.Context, tx *sql.Tx, p db.ImportBatchParams, issue db.Issue, importLink db.ImportLink, states map[string]*importIssueState, linkID int64) (bool, error) {
	fromID, toID, err := importLinkEndpoints(ctx, tx, p, issue, importLink, states)
	if err != nil {
		return false, err
	}
	link, err := scanLink(tx.QueryRowContext(ctx, linkSelect+` WHERE id = ?`, linkID))
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return link.FromIssueID == fromID && link.ToIssueID == toID && link.Type == importLink.Type, nil
}

func importLinkEndpoints(ctx context.Context, tx *sql.Tx, p db.ImportBatchParams, issue db.Issue, importLink db.ImportLink, states map[string]*importIssueState) (int64, int64, error) {
	targetIssue, err := resolveImportLinkTarget(ctx, tx, p, states, importLink.TargetExternalID)
	if err != nil {
		return 0, 0, err
	}
	fromID, toID := issue.ID, targetIssue.ID
	if importLink.Type == "related" && fromID > toID {
		fromID, toID = toID, fromID
	}
	return fromID, toID, nil
}

func resolveImportLinkTarget(ctx context.Context, tx *sql.Tx, p db.ImportBatchParams, states map[string]*importIssueState, externalID string) (db.Issue, error) {
	if state, ok := states[externalID]; ok {
		return state.issue, nil
	}
	mapping, err := importMappingBySource(ctx, tx, p.ProjectID, p.Source, "issue", externalID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return db.Issue{}, fmt.Errorf("%w: import link target %q", db.ErrNotFound, externalID)
		}
		return db.Issue{}, err
	}
	if mapping.IssueID == nil {
		return db.Issue{}, fmt.Errorf("%w: import link target %q", db.ErrNotFound, externalID)
	}
	issue, err := lookupIssueByIDTxIncludingDeleted(ctx, tx, *mapping.IssueID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return db.Issue{}, fmt.Errorf("%w: import link target %q", db.ErrNotFound, externalID)
		}
		return db.Issue{}, err
	}
	return issue, nil
}
