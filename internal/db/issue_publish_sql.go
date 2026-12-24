package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// IssuePublicationSQL implements issue publication once for both SQL backends.
// Each store supplies its transaction, locking, and row-scanning primitives.
type IssuePublicationSQL struct {
	// Postgres row-locks the project in guards that run inside other writers.
	// SQLite's single writer already serializes them.
	Postgres bool
	// Transact runs a retried write transaction holding the project's lock.
	Transact func(ctx context.Context, projectID int64, run func(*sql.Tx) error) error
	// Time encodes a timestamp the way the backend stores sync claim times.
	Time func(time.Time) any
	// Binding returns one issue sync binding or ErrNotFound.
	Binding func(ctx context.Context, tx Transaction, bindingID int64) (IssueSyncBinding, error)
	// Issue returns an issue in a live project, including deleted issues only for unlink.
	Issue           func(ctx context.Context, tx *sql.Tx, projectID, issueID int64, include IncludeDeleted) (Issue, error)
	RejectSpoke     func(ctx context.Context, tx *sql.Tx, projectID int64) error
	MappingByID     func(ctx context.Context, tx *sql.Tx, id int64) (ImportMapping, error)
	MappingBySource func(ctx context.Context, tx *sql.Tx, projectID int64, source, externalID string) (ImportMapping, error)
	AdoptMapping    func(ctx context.Context, tx *sql.Tx, projectID int64, source, externalID string, legacy []string) (ImportMapping, bool, error)
	// InsertEvent appends a local-only audit event for the guarded issue.
	InsertEvent func(ctx context.Context, tx *sql.Tx, guard IssuePublicationGuard, eventType, actor, payload string) (Event, error)
}

func (a IssuePublicationSQL) pending(ctx context.Context, tx Transaction, projectUID string) (*IssuePublication, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, IssuePublicationMetaPrefix+projectUID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeIssuePublication(raw)
}

func decodeIssuePublication(raw string) (*IssuePublication, error) {
	var p IssuePublication
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil, fmt.Errorf("%w: invalid publication recovery state", ErrImportValidation)
	}
	return &p, nil
}

// Pending returns the project's unfinished publication, if any. lock makes
// PostgreSQL wait for a concurrent publication step on the same project.
func (a IssuePublicationSQL) Pending(ctx context.Context, tx Transaction, projectID int64, lock bool) (*IssuePublication, error) {
	query := `SELECT uid FROM projects WHERE id=$1`
	if lock && a.Postgres {
		query += ` FOR UPDATE`
	}
	var projectUID string
	err := tx.QueryRowContext(ctx, query, projectID).Scan(&projectUID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a.pending(ctx, tx, projectUID)
}

// Save rewrites an existing recovery record.
func (a IssuePublicationSQL) Save(ctx context.Context, tx Transaction, p *IssuePublication) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE meta SET value=$1 WHERE key=$2`, string(raw), IssuePublicationMetaPrefix+p.ProjectUID)
	return err
}

func (a IssuePublicationSQL) clear(ctx context.Context, tx Transaction, projectUID string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, IssuePublicationMetaPrefix+projectUID)
	return err
}

func (a IssuePublicationSQL) pendingError(ctx context.Context, tx Transaction, p *IssuePublication) error {
	issueRef := p.IssueUID
	var projectName, shortID string
	err := tx.QueryRowContext(ctx, `SELECT pr.name, i.short_id FROM projects pr JOIN issues i ON i.project_id=pr.id WHERE pr.uid=$1 AND i.uid=$2`, p.ProjectUID, p.IssueUID).Scan(&projectName, &shortID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if projectName != "" && shortID != "" {
		issueRef = projectName + "#" + shortID
	}
	return &IssuePublicationPendingError{AttemptUID: p.AttemptUID, Provider: p.Provider, IssueUID: p.IssueUID, IssueRef: issueRef, Phase: p.Phase}
}

// PendingIssuePublication reads the project's recovery record.
func (a IssuePublicationSQL) PendingIssuePublication(ctx context.Context, query Transaction, projectID int64) (*IssuePublication, error) {
	var raw string
	err := query.QueryRowContext(ctx, `SELECT m.value FROM projects p JOIN meta m ON m.key = CAST($1 AS TEXT) || p.uid WHERE p.id=$2`, IssuePublicationMetaPrefix, projectID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeIssuePublication(raw)
}

// owner returns the issue's mapping in source, and rejects an issue owned by
// an external root. Only links can join an issue owned by another source.
func (a IssuePublicationSQL) owner(ctx context.Context, tx *sql.Tx, projectID, issueID int64, source string, link bool) (*ImportMapping, error) {
	var roots int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM external_root_bindings WHERE issue_id=$1 AND active=1`, issueID).Scan(&roots); err != nil {
		return nil, err
	}
	if roots != 0 {
		return nil, ErrExternalRootIssueSyncConflict
	}
	var id sql.NullInt64
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT MIN(CASE WHEN source=$3 THEN id END), COUNT(*) FROM import_mappings WHERE project_id=$1 AND issue_id=$2 AND object_type='issue'`, projectID, issueID, source).Scan(&id, &count); err != nil {
		return nil, err
	}
	if !id.Valid {
		if count > 0 && !link {
			return nil, fmt.Errorf("%w: issue already has another source owner", ErrImportValidation)
		}
		return nil, nil
	}
	m, err := a.MappingByID(ctx, tx, id.Int64)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

func (a IssuePublicationSQL) claimHeld(ctx context.Context, tx *sql.Tx, g IssuePublicationGuard) error {
	var held int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_sync_status WHERE binding_id=$1 AND sync_started_at=$2`, g.BindingID, a.Time(g.StartedAt)).Scan(&held); err != nil {
		return err
	}
	if held != 1 {
		return ErrIssueSyncAlreadyRunning
	}
	return nil
}

// claimedBinding returns the binding only while it is the version the guard
// claimed and the guard still holds its sync claim.
func (a IssuePublicationSQL) claimedBinding(ctx context.Context, tx *sql.Tx, g IssuePublicationGuard) (IssueSyncBinding, error) {
	b, err := a.Binding(ctx, tx, g.BindingID)
	if err != nil {
		return b, err
	}
	if b.ProjectID != g.ProjectID || !b.UpdatedAt.Equal(g.BindingUpdatedAt) {
		return b, ErrIssueSyncBindingChanged
	}
	return b, a.claimHeld(ctx, tx, g)
}

func (a IssuePublicationSQL) guardedIssue(ctx context.Context, tx *sql.Tx, g IssuePublicationGuard) (Issue, error) {
	issue, err := a.Issue(ctx, tx, g.ProjectID, g.IssueID, IncludeDeletedNo)
	if err != nil {
		return issue, err
	}
	if issue.UID != g.IssueUID || issue.ProjectUID != g.ProjectUID {
		return issue, fmt.Errorf("%w: publication issue changed", ErrImportValidation)
	}
	return issue, nil
}

// ClaimIssuePublication takes the binding's sync claim for one issue, or
// reports the mapping of an issue that is already published.
func (a IssuePublicationSQL) ClaimIssuePublication(ctx context.Context, in IssuePublicationClaimParams) (IssuePublicationClaim, error) {
	var out IssuePublicationClaim
	err := a.Transact(ctx, in.ProjectID, func(tx *sql.Tx) error {
		out = IssuePublicationClaim{}
		var bindingID int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM issue_sync_bindings WHERE project_id=$1 AND provider=$2`, in.ProjectID, in.Provider).Scan(&bindingID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		b, err := a.Binding(ctx, tx, bindingID)
		if err != nil {
			return err
		}
		issue, err := a.Issue(ctx, tx, in.ProjectID, in.IssueID, IncludeDeletedNo)
		if err != nil {
			return err
		}
		if err := a.RejectSpoke(ctx, tx, in.ProjectID); err != nil {
			return err
		}
		pending, err := a.pending(ctx, tx, issue.ProjectUID)
		if err != nil {
			return err
		}
		if in.Link {
			if !b.Enabled {
				return ErrIssueSyncNotEnabled
			}
			if !IssueSyncLinkOnly(b.Config) {
				return fmt.Errorf("%w: %s sync on this project imports tasks. Links need a binding enabled with --link-only.", ErrImportValidation, IssueSyncLabel(b.Provider)) //nolint:revive,staticcheck // The daemon shows this sentence to the user as written.
			}
			if pending != nil {
				return a.pendingError(ctx, tx, pending)
			}
		}
		owned, err := a.owner(ctx, tx, in.ProjectID, in.IssueID, b.SourceKey, in.Link)
		if err != nil {
			return err
		}
		if owned != nil {
			out = IssuePublicationClaim{Binding: b, Issue: issue, Mapping: owned}
			return nil
		}
		if pending != nil && (pending.IssueUID != issue.UID || pending.BindingID != b.ID) {
			return a.pendingError(ctx, tx, pending)
		}
		recovery := in.Link || in.Recovery || pending != nil
		if !recovery && !b.Enabled {
			return ErrIssueSyncNotEnabled
		}
		if !recovery && issue.Status != "open" {
			return fmt.Errorf("%w: only open issues can be published", ErrImportValidation)
		}
		res, err := tx.ExecContext(ctx, `UPDATE issue_sync_status SET sync_started_at=$1, last_attempt_at=$1 WHERE binding_id=$2 AND (sync_started_at IS NULL OR sync_started_at<$3)`, a.Time(in.Now), b.ID, a.Time(in.StaleBefore))
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrIssueSyncAlreadyRunning
		}
		out = IssuePublicationClaim{Binding: b, Issue: issue, Pending: pending, Guard: IssuePublicationGuard{
			ProjectID: in.ProjectID, ProjectUID: issue.ProjectUID, IssueID: in.IssueID, IssueUID: issue.UID,
			BindingID: b.ID, BindingUpdatedAt: b.UpdatedAt, StartedAt: in.Now,
			ContentRevision: issue.ContentRevision, Recovery: recovery,
		}}
		return nil
	})
	return out, err
}

// BeginIssuePublication records the attempt before its single remote create.
func (a IssuePublicationSQL) BeginIssuePublication(ctx context.Context, g IssuePublicationGuard, attemptUID string) (IssuePublication, error) {
	var out IssuePublication
	if g.Recovery || attemptUID == "" {
		return out, fmt.Errorf("%w: invalid publication attempt", ErrImportValidation)
	}
	err := a.Transact(ctx, g.ProjectID, func(tx *sql.Tx) error {
		b, err := a.claimedBinding(ctx, tx, g)
		if err != nil {
			return err
		}
		if !b.Enabled {
			return ErrIssueSyncNotEnabled
		}
		old, err := a.pending(ctx, tx, g.ProjectUID)
		if err != nil {
			return err
		}
		if old != nil {
			return a.pendingError(ctx, tx, old)
		}
		issue, err := a.guardedIssue(ctx, tx, g)
		if err != nil {
			return err
		}
		if issue.ContentRevision != g.ContentRevision || issue.Status != "open" {
			return fmt.Errorf("%w: publication issue changed", ErrImportValidation)
		}
		owned, err := a.owner(ctx, tx, g.ProjectID, g.IssueID, b.SourceKey, false)
		if err != nil {
			return err
		}
		if owned != nil {
			return fmt.Errorf("%w: issue already published", ErrImportValidation)
		}
		out = IssuePublication{
			AttemptUID: attemptUID, ProjectUID: g.ProjectUID, IssueUID: g.IssueUID, BindingID: b.ID,
			Provider: b.Provider, SourceKey: b.SourceKey, ContentRevision: g.ContentRevision,
			Phase: IssuePublicationDispatching,
		}
		raw, err := json.Marshal(out)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2)`, IssuePublicationMetaPrefix+g.ProjectUID, string(raw))
		return err
	})
	return out, err
}

// RecordIssuePublicationCreated keeps a confirmed remote identity for
// attachment or recovery. It needs no live claim: the identity stays true
// even if the binding changed during the remote request.
func (a IssuePublicationSQL) RecordIssuePublicationCreated(ctx context.Context, g IssuePublicationGuard, attemptUID string, remote IssuePublicationRemote) error {
	return a.Transact(ctx, g.ProjectID, func(tx *sql.Tx) error {
		p, err := a.pending(ctx, tx, g.ProjectUID)
		if err != nil {
			return err
		}
		if p == nil || p.AttemptUID != attemptUID || p.IssueUID != g.IssueUID || p.BindingID != g.BindingID ||
			remote.ExternalID == "" || (p.Remote != nil && p.Remote.ExternalID != remote.ExternalID) {
			return fmt.Errorf("%w: publication identity does not match the pending attempt", ErrImportValidation)
		}
		p.Remote, p.Phase = &remote, IssuePublicationCreated
		return a.Save(ctx, tx, p)
	})
}

// AttachIssuePublication atomically links the verified remote object to the
// claimed issue, clears the attempt, and records the audit event.
func (a IssuePublicationSQL) AttachIssuePublication(ctx context.Context, in IssuePublicationAttach) (ImportMapping, []Event, error) {
	var mapping ImportMapping
	var events []Event
	g, remote := in.Guard, in.Remote
	err := a.Transact(ctx, g.ProjectID, func(tx *sql.Tx) error {
		events = nil
		b, err := a.claimedBinding(ctx, tx, g)
		if err != nil {
			return err
		}
		p, err := a.pending(ctx, tx, g.ProjectUID)
		if err != nil {
			return err
		}
		mismatch := strings.TrimSpace(in.Actor) == "" || remote.ExternalID == "" || (remote.Status != "open" && remote.Status != "closed")
		if in.Link {
			mismatch = mismatch || !b.Enabled || !IssueSyncLinkOnly(b.Config) || p != nil || in.AttemptUID != ""
			remote.SourceUpdatedAt, remote.SourceSnapshot, remote.ObservationOnly = nil, nil, false
		} else if p == nil {
			// Restore adoption has no attempt and must not race ordinary sync.
			mismatch = mismatch || in.AttemptUID != "" || b.Enabled
		} else {
			mismatch = mismatch || p.AttemptUID != in.AttemptUID || p.IssueUID != g.IssueUID || p.BindingID != b.ID || p.SourceKey != b.SourceKey ||
				(p.Remote != nil && p.Remote.ExternalID != remote.ExternalID)
		}
		if mismatch {
			return fmt.Errorf("%w: publication does not match the pending attempt", ErrImportValidation)
		}
		issue, err := a.guardedIssue(ctx, tx, g)
		if err != nil {
			return err
		}
		if err := a.RejectSpoke(ctx, tx, g.ProjectID); err != nil {
			return err
		}
		if in.Link && issue.Status != remote.Status {
			return fmt.Errorf("%w: %s is %s in Kata but %s in %s. Make them match, then link again.", ErrImportValidation, issue.ShortID, issue.Status, remote.Status, IssueSyncLabel(b.Provider)) //nolint:revive,staticcheck // The daemon shows this sentence to the user as written.
		}
		owned, err := a.owner(ctx, tx, g.ProjectID, g.IssueID, b.SourceKey, in.Link)
		if err != nil {
			return err
		}
		if owned != nil && owned.ExternalID != remote.ExternalID {
			return fmt.Errorf("%w: issue already published", ErrImportValidation)
		}
		for _, alias := range remote.LegacyExternalIDs {
			if alias == "" || alias == remote.ExternalID {
				continue
			}
			legacy, err := a.MappingBySource(ctx, tx, g.ProjectID, b.SourceKey, alias)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if legacy.IssueID == nil || *legacy.IssueID != g.IssueID {
				return fmt.Errorf("%w: remote object already maps to another issue", ErrImportValidation)
			}
		}
		var found bool
		mapping, found, err = a.AdoptMapping(ctx, tx, g.ProjectID, b.SourceKey, remote.ExternalID, remote.LegacyExternalIDs)
		if err != nil {
			return err
		}
		if !found {
			// A retry may read edits made since creation. Compare the first import
			// against the text we sent while we can still recover it.
			if p != nil && p.ContentRevision == issue.ContentRevision && remote.SourceSnapshot != nil && remote.SourceSnapshot.Title != nil {
				snapshot := *remote.SourceSnapshot
				snapshot.Title, snapshot.Body = &issue.Title, &issue.Body
				remote.SourceSnapshot = &snapshot
			}
			// The object was created open, so its close is a change to import.
			// Observation-only providers leave the status unobserved below.
			if p != nil && !remote.ObservationOnly && remote.Status == "closed" && issue.Status == "open" {
				snapshot := SourceSnapshot{}
				if remote.SourceSnapshot != nil {
					snapshot = *remote.SourceSnapshot
				}
				snapshot.ClosedBeforeAttach, snapshot.State = true, nil
				remote.SourceSnapshot = &snapshot
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO import_mappings(source,external_id,object_type,project_id,issue_id,source_updated_at,source_snapshot) VALUES($1,$2,'issue',$3,$4,$5,$6) ON CONFLICT(source,external_id,object_type,project_id) DO NOTHING`,
				b.SourceKey, remote.ExternalID, g.ProjectID, g.IssueID, publishedSourceVersion(p, issue, remote), remote.SourceSnapshot); err != nil {
				return err
			}
			if mapping, err = a.MappingBySource(ctx, tx, g.ProjectID, b.SourceKey, remote.ExternalID); err != nil {
				return err
			}
		}
		if mapping.IssueID == nil || *mapping.IssueID != g.IssueID {
			return fmt.Errorf("%w: remote object already maps to another issue", ErrImportValidation)
		}
		mode, err := IssueStatusMode(b.Config)
		if err != nil {
			return err
		}
		var observedAt, rawStatus, pendingEvent any
		if !remote.Version.IsZero() {
			observedAt, rawStatus = remote.Version.UTC().Format(time.RFC3339Nano), remote.RawStatus
		}
		if p != nil && mode == "two-way" && p.PendingEventUID != "" {
			pendingEvent = p.PendingEventUID
		}
		// An observation-only import keeps the native status while the provider
		// repeats a recorded observation. Recording a remote status that differs
		// from the native one would hide it from the first import, so leave it
		// unobserved. The exception is a native close made after publication
		// began: the remote is still open, and recording that keeps the first
		// import from reopening the issue.
		if remote.ObservationOnly && remote.Status != issue.Status && pendingEvent == nil && (issue.Status != "closed" || remote.Status != "open") {
			observedAt, rawStatus = nil, nil
		}
		if _, err = tx.ExecContext(ctx, `UPDATE import_mappings SET observed_status=$1,observed_status_at=$2,remote_locator=NULLIF($3,''),pending_event_uid=$4 WHERE id=$5`, rawStatus, observedAt, remote.Locator, pendingEvent, mapping.ID); err != nil {
			return err
		}
		if remote.ObservationOnly && !found {
			published := issue.ContentRevision
			if p != nil {
				published = p.ContentRevision
			}
			config, err := WithIssueSyncPublishedRevision(b.Config, remote.ExternalID, published)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE issue_sync_bindings SET config_json=$1, updated_at=$2 WHERE id=$3`, string(config), a.Time(NextIssueSyncBindingUpdatedAt(b.UpdatedAt, time.Now())), b.ID); err != nil {
				return err
			}
		}
		if p != nil {
			if err := a.clear(ctx, tx, g.ProjectUID); err != nil {
				return err
			}
		} else if found {
			// A repeated restore adoption already holds this link.
			return nil
		}
		payload, err := IssuePublishedPayload(in.AttemptUID, b.Provider, remote.ExternalID, remote.URL, p == nil)
		if err != nil {
			return err
		}
		eventType := IssuePublishedEventType
		if in.Link {
			eventType = "issue.status_linked"
		}
		event, err := a.InsertEvent(ctx, tx, g, eventType, in.Actor, payload)
		if err != nil {
			return err
		}
		events = []Event{event}
		return nil
	})
	return mapping, events, err
}

// publishedSourceVersion is the source timestamp a new mapping starts from.
// When the native title or body changed after the attempt's snapshot was sent,
// it is dated just after the observed remote version, so the import keeps the
// native text until the provider changes the object again. Observation-only
// providers have no source clock; their first import compares the published
// content revision instead.
func publishedSourceVersion(p *IssuePublication, issue Issue, remote IssuePublicationRemote) any {
	if remote.ObservationOnly {
		return nil
	}
	version := remote.SourceUpdatedAt
	if p != nil && p.ContentRevision != issue.ContentRevision && !remote.Version.IsZero() {
		if version == nil {
			version = &remote.Version
		}
		version = new(version.Add(time.Millisecond))
	}
	if version == nil {
		return nil
	}
	return version.UTC().Format(time.RFC3339Nano)
}

// ResolveIssuePublication clears an attempt on an attributed attestation that
// it created no remote object, and records that as a local audit event.
func (a IssuePublicationSQL) ResolveIssuePublication(ctx context.Context, in IssuePublicationResolve) ([]Event, error) {
	if strings.TrimSpace(in.Message) == "" || strings.TrimSpace(in.Actor) == "" || in.AttemptUID == "" {
		return nil, fmt.Errorf("%w: resolution requires an attempt, actor, and message", ErrImportValidation)
	}
	g := in.Guard
	var events []Event
	err := a.Transact(ctx, g.ProjectID, func(tx *sql.Tx) error {
		events = nil
		if err := a.claimHeld(ctx, tx, g); err != nil {
			return err
		}
		p, err := a.pending(ctx, tx, g.ProjectUID)
		if err != nil {
			return err
		}
		if p == nil || p.AttemptUID != in.AttemptUID || p.IssueUID != g.IssueUID || p.BindingID != g.BindingID {
			return fmt.Errorf("%w: resolution does not match the pending attempt", ErrImportValidation)
		}
		payload, err := json.Marshal(struct {
			AttemptUID string `json:"attempt_uid"`
			Message    string `json:"message"`
			Provider   string `json:"provider"`
			Resolution string `json:"resolution"`
		}{in.AttemptUID, in.Message, p.Provider, "not_created"})
		if err != nil {
			return err
		}
		event, err := a.InsertEvent(ctx, tx, g, IssuePublicationResolvedEventType, in.Actor, string(payload))
		if err != nil {
			return err
		}
		events = []Event{event}
		return a.clear(ctx, tx, g.ProjectUID)
	})
	return events, err
}

// ReleaseIssuePublication returns the guard's sync claim.
func (a IssuePublicationSQL) ReleaseIssuePublication(ctx context.Context, g IssuePublicationGuard) error {
	return a.Transact(ctx, g.ProjectID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE issue_sync_status SET sync_started_at=NULL WHERE binding_id=$1 AND sync_started_at=$2`, g.BindingID, a.Time(g.StartedAt))
		return err
	})
}

// EnsureNoPending rejects a change that would strand an unfinished
// publication. issueID zero protects the whole project; otherwise only the
// pending issue is protected and other issues stay writable.
func (a IssuePublicationSQL) EnsureNoPending(ctx context.Context, tx Transaction, projectID, issueID int64) error {
	p, err := a.Pending(ctx, tx, projectID, true)
	if err != nil || p == nil {
		return err
	}
	if issueID != 0 {
		var issueUID string
		err = tx.QueryRowContext(ctx, `SELECT uid FROM issues WHERE id=$1 AND project_id=$2`, issueID, projectID).Scan(&issueUID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && issueUID != p.IssueUID) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return a.pendingError(ctx, tx, p)
}

// EnsureImportAllowed blocks content import from a source whose publication is
// unfinished: importing its remote object would create a second native issue.
func (a IssuePublicationSQL) EnsureImportAllowed(ctx context.Context, tx Transaction, projectUID, source string) error {
	p, err := a.pending(ctx, tx, projectUID)
	if err != nil || p == nil || p.SourceKey != source {
		return err
	}
	return fmt.Errorf("%w: unresolved publication %s blocks content import", ErrImportValidation, p.AttemptUID)
}

// EnsureMappingAllowed keeps a mapping write from claiming the pending issue
// or the remote identity its attempt already holds.
func (a IssuePublicationSQL) EnsureMappingAllowed(ctx context.Context, tx Transaction, params ImportMappingParams) error {
	if params.ObjectType != "issue" {
		return nil
	}
	p, err := a.Pending(ctx, tx, params.ProjectID, true)
	if err != nil || p == nil {
		return err
	}
	if params.IssueID != nil {
		if err := a.EnsureNoPending(ctx, tx, params.ProjectID, *params.IssueID); err != nil {
			return err
		}
	}
	if p.SourceKey == params.Source && p.Remote != nil && p.Remote.ExternalID == params.ExternalID {
		return a.pendingError(ctx, tx, p)
	}
	return nil
}

// EnsureReplayAllowed keeps a full restore, which already holds the backend's
// exclusive restore lock, from replacing live identities under an attempt.
func (a IssuePublicationSQL) EnsureReplayAllowed(ctx context.Context, tx Transaction) error {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE substr(key,1,length($1))=$1 ORDER BY key LIMIT 1`, IssuePublicationMetaPrefix).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	p, err := decodeIssuePublication(raw)
	if err != nil {
		return err
	}
	return a.pendingError(ctx, tx, p)
}

// EnsureProjection keeps a federation rebuild from deleting the pending issue.
// A scoped rebuild checks it only when the scope includes it.
func (a IssuePublicationSQL) EnsureProjection(ctx context.Context, tx Transaction, projectID int64, projection FoldProjection, scope []string) error {
	p, err := a.Pending(ctx, tx, projectID, false)
	if err != nil || p == nil || (len(scope) > 0 && !slices.Contains(scope, p.IssueUID)) {
		return err
	}
	if issue, ok := projection.Issues[p.IssueUID]; ok && issue.DeletedAt == nil {
		return nil
	}
	return a.pendingError(ctx, tx, p)
}

// PendingTwoWay returns an attempt only if its own binding accepts outbound changes.
func (a IssuePublicationSQL) PendingTwoWay(ctx context.Context, tx Transaction, projectID int64) (*IssuePublication, error) {
	p, err := a.Pending(ctx, tx, projectID, false)
	if err != nil || p == nil {
		return nil, err
	}
	b, err := a.Binding(ctx, tx, p.BindingID)
	if err != nil {
		return nil, err
	}
	mode, err := IssueStatusMode(b.Config)
	if err != nil || mode != "two-way" {
		return nil, err
	}
	return p, nil
}

// RecordStatusIntent keeps a two-way status change made to the pending issue.
// It has no mapping yet, so the attempt carries the intent until attachment.
func (a IssuePublicationSQL) RecordStatusIntent(ctx context.Context, tx Transaction, event Event) error {
	p, err := a.pending(ctx, tx, event.ProjectUID)
	if err != nil || p == nil || event.IssueUID == nil || p.IssueUID != *event.IssueUID {
		return err
	}
	b, err := a.Binding(ctx, tx, p.BindingID)
	if err != nil {
		return err
	}
	mode, err := IssueStatusMode(b.Config)
	if err != nil || mode != "two-way" {
		return err
	}
	p.PendingEventUID = event.UID
	return a.Save(ctx, tx, p)
}

// ClearStatusIntent revokes the attempt's status intent when its binding
// changes to one-way, as the same update does for existing mappings.
func (a IssuePublicationSQL) ClearStatusIntent(ctx context.Context, tx Transaction, binding IssueSyncBinding) error {
	p, err := a.Pending(ctx, tx, binding.ProjectID, false)
	if err != nil || p == nil || p.SourceKey != binding.SourceKey || p.PendingEventUID == "" {
		return err
	}
	p.PendingEventUID = ""
	return a.Save(ctx, tx, p)
}

// EnsureMoveAllowed keeps a move from carrying the issue's mappings onto an
// identity the target project has reserved for recovery, or away from a
// source binding that owns the mapping.
func (a IssuePublicationSQL) EnsureMoveAllowed(ctx context.Context, tx *sql.Tx, issueID, sourceProjectID, targetProjectID int64) error {
	return a.ensureMoveAllowed(ctx, tx, issueID, sourceProjectID, targetProjectID, false)
}

// EnsureReplayedMoveAllowed applies the move limits to a federated move. A
// spoke's own sync, left disabled when it joined, can't refuse a move its hub
// already accepted.
func (a IssuePublicationSQL) EnsureReplayedMoveAllowed(ctx context.Context, tx *sql.Tx, issueID, sourceProjectID, targetProjectID int64) error {
	var spoke bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1 AND role='spoke')`, sourceProjectID).Scan(&spoke); err != nil {
		return err
	}
	return a.ensureMoveAllowed(ctx, tx, issueID, sourceProjectID, targetProjectID, spoke)
}

func (a IssuePublicationSQL) ensureMoveAllowed(ctx context.Context, tx *sql.Tx, issueID, sourceProjectID, targetProjectID int64, hubAccepted bool) error {
	rows, err := tx.QueryContext(ctx, `SELECT m.source, m.external_id, b.display_name, b.config_json FROM import_mappings m
 LEFT JOIN issue_sync_bindings b ON b.project_id=m.project_id AND b.source_key=m.source
 WHERE m.issue_id=$1 AND m.project_id=$2 AND m.object_type='issue'`, issueID, sourceProjectID)
	if err != nil {
		return err
	}
	var mappings []ImportMappingParams
	for rows.Next() {
		m := ImportMappingParams{ProjectID: targetProjectID, ObjectType: "issue", IssueID: &issueID}
		var displayName sql.NullString
		var config []byte
		if err := rows.Scan(&m.Source, &m.ExternalID, &displayName, &config); err != nil {
			return errors.Join(err, rows.Close())
		}
		if config != nil {
			if !hubAccepted {
				return errors.Join(&IssueMoveSyncError{DisplayName: displayName.String, SourceKey: m.Source}, rows.Close())
			}
			unimported, err := HasIssueSyncPublishedRevision(config, m.ExternalID)
			if err != nil {
				return errors.Join(err, rows.Close())
			}
			if unimported {
				return errors.Join(fmt.Errorf("%w: a published issue must complete its first import before it can move", ErrImportValidation), rows.Close())
			}
		}
		mappings = append(mappings, m)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, m := range mappings {
		if err := a.EnsureMappingAllowed(ctx, tx, m); err != nil {
			return err
		}
	}
	return nil
}

// UnlinkIssueStatus removes a single mapping while holding the binding against concurrent sync.
func (a IssuePublicationSQL) UnlinkIssueStatus(ctx context.Context, in IssuePublicationClaimParams, actor string) (ImportMapping, []Event, error) {
	var mapping ImportMapping
	var events []Event
	err := a.Transact(ctx, in.ProjectID, func(tx *sql.Tx) error {
		if strings.TrimSpace(actor) == "" {
			return fmt.Errorf("%w: actor required", ErrImportValidation)
		}
		if err := a.RejectSpoke(ctx, tx, in.ProjectID); err != nil {
			return err
		}
		issue, err := a.Issue(ctx, tx, in.ProjectID, in.IssueID, IncludeDeletedYes)
		if err != nil {
			return err
		}
		var id int64
		err = tx.QueryRowContext(ctx, `SELECT id FROM issue_sync_bindings WHERE project_id=$1 AND provider=$2`, in.ProjectID, in.Provider).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		b, err := a.Binding(ctx, tx, id)
		if err != nil {
			return err
		}
		if !IssueSyncLinkOnly(b.Config) {
			return fmt.Errorf("%w: %s sync on this project imports tasks; unlink works only on a binding enabled with --link-only", ErrImportValidation, IssueSyncLabel(b.Provider))
		}
		m, err := a.owner(ctx, tx, in.ProjectID, in.IssueID, b.SourceKey, true)
		if err != nil {
			return err
		}
		if m == nil {
			return fmt.Errorf("%w: %s has no status link to %s", ErrImportValidation, issue.ShortID, IssueSyncLabel(b.Provider))
		}
		res, err := tx.ExecContext(ctx, `UPDATE issue_sync_status SET sync_started_at=NULL WHERE binding_id=$1 AND (sync_started_at IS NULL OR sync_started_at<$2)`, id, a.Time(in.StaleBefore))
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrIssueSyncAlreadyRunning
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM import_mappings WHERE id=$1`, m.ID); err != nil {
			return err
		}
		payload, err := IssuePublishedPayload("", b.Provider, m.ExternalID, "", true)
		if err != nil {
			return err
		}
		g := IssuePublicationGuard{ProjectID: in.ProjectID, ProjectUID: issue.ProjectUID, IssueID: in.IssueID, IssueUID: issue.UID, BindingID: id}
		event, err := a.InsertEvent(ctx, tx, g, "issue.status_unlinked", actor, payload)
		if err != nil {
			return err
		}
		mapping, events = *m, []Event{event}
		return nil
	})
	return mapping, events, err
}
