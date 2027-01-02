package feddb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
)

func metaLikePattern(prefix string) string {
	var b strings.Builder
	b.Grow(len(prefix) + 8)
	for i := range len(prefix) {
		c := prefix[i]
		if c == '\\' || c == '%' || c == '_' {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	b.WriteByte('%')
	return b.String()
}

// RelayEnvelopeSubjects decodes a relay event envelope and returns its primary
// subject and any subjects joined to it.
func RelayEnvelopeSubjects(env db.RelayEnvelope) (string, []string, error) {
	source, err := db.DecodeRelaySourceEvent(env.Body)
	if err != nil {
		return "", nil, err
	}
	subject, joined := db.FederationPushSubjects(db.Event{
		IssueUID:        source.IssueUID,
		RelatedIssueUID: source.RelatedIssueUID,
		Type:            source.Type,
		Payload:         string(source.Payload),
	})
	return subject, joined, nil
}

// ExpandRelaySubjectGroup computes the fixed-point connected component of
// envelopes linked to seedSubjects or explicitSeqs, returning sorted subjects
// and matched envelopes in ascending sequence order.
func ExpandRelaySubjectGroup(envelopes []db.RelayEnvelope, seedSubjects []string, explicitSeqs map[int64]bool) ([]string, []db.RelayEnvelope, error) {
	type parsedEnv struct {
		env      db.RelayEnvelope
		subjects []string
	}
	parsed := make([]parsedEnv, len(envelopes))
	for i, env := range envelopes {
		subj, joined, err := RelayEnvelopeSubjects(env)
		if err != nil {
			return nil, nil, err
		}
		all := make([]string, 0, 1+len(joined))
		all = append(all, subj)
		all = append(all, joined...)
		parsed[i] = parsedEnv{env: env, subjects: all}
	}

	heldSubjects := make(map[string]bool, len(seedSubjects))
	for _, s := range seedSubjects {
		if s != "" {
			heldSubjects[s] = true
		}
	}
	matchedIdx := make([]bool, len(parsed))
	for i, item := range parsed {
		if explicitSeqs[item.env.Sequence] {
			matchedIdx[i] = true
			for _, s := range item.subjects {
				heldSubjects[s] = true
			}
		}
	}
	for {
		changed := false
		for i, item := range parsed {
			if matchedIdx[i] {
				continue
			}
			hit := false
			for _, s := range item.subjects {
				if heldSubjects[s] {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
			matchedIdx[i] = true
			changed = true
			for _, s := range item.subjects {
				if !heldSubjects[s] {
					heldSubjects[s] = true
				}
			}
		}
		if !changed {
			break
		}
	}

	subjects := slices.Collect(maps.Keys(heldSubjects))
	slices.Sort(subjects)
	var matched []db.RelayEnvelope
	for i, item := range parsed {
		if matchedIdx[i] {
			matched = append(matched, item.env)
		}
	}
	slices.SortFunc(matched, func(a, b db.RelayEnvelope) int {
		if a.Sequence < b.Sequence {
			return -1
		}
		if a.Sequence > b.Sequence {
			return 1
		}
		return 0
	})
	return subjects, matched, nil
}

// ListRelayPushHoldsTx reads all RelayPushHold metadata rows for bindingUID.
func ListRelayPushHoldsTx(ctx context.Context, tx *sql.Tx, bindingUID string) ([]db.RelayPushHold, error) {
	prefix := db.RelayPushHoldPrefixForBinding(bindingUID)
	rows, err := tx.QueryContext(ctx, `SELECT value FROM meta WHERE key LIKE $1 ESCAPE '\' ORDER BY key`, metaLikePattern(prefix))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var holds []db.RelayPushHold
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var hold db.RelayPushHold
		if err := json.Unmarshal([]byte(raw), &hold); err != nil {
			return nil, fmt.Errorf("decode relay push hold: %w", err)
		}
		holds = append(holds, hold)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	slices.SortFunc(holds, func(a, b db.RelayPushHold) int {
		if a.QuarantineID < b.QuarantineID {
			return -1
		}
		if a.QuarantineID > b.QuarantineID {
			return 1
		}
		return 0
	})
	return holds, nil
}

// ActiveRelayPushHoldsTx returns all push holds for bindingUID whose backing
// federation_quarantine row is still unresolved (skipped_at IS NULL).
func ActiveRelayPushHoldsTx(ctx context.Context, tx *sql.Tx, bindingUID string) ([]db.RelayPushHold, error) {
	all, err := ListRelayPushHoldsTx(ctx, tx, bindingUID)
	if err != nil || len(all) == 0 {
		return nil, err
	}
	active := make([]db.RelayPushHold, 0, len(all))
	for _, hold := range all {
		var open bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_quarantine WHERE id=$1 AND skipped_at IS NULL)`, hold.QuarantineID).Scan(&open); err != nil {
			return nil, err
		}
		if open {
			active = append(active, hold)
		}
	}
	return active, nil
}

// HeldRelaySourceUIDsTx returns the set of event source UIDs currently
// protected by active push holds on bindingUID.
func HeldRelaySourceUIDsTx(ctx context.Context, tx *sql.Tx, bindingUID string) (map[string]bool, error) {
	holds, err := ActiveRelayPushHoldsTx(ctx, tx, bindingUID)
	if err != nil || len(holds) == 0 {
		return nil, err
	}
	uids := make(map[string]bool)
	for _, hold := range holds {
		for _, env := range hold.Envelopes {
			uids[env.SourceUID] = true
		}
	}
	return uids, nil
}

// HasNonHoldRelayQuarantineTx reports whether projectID has any active
// quarantine that is NOT a per-task relay push hold (i.e. a pull quarantine or
// a project-wide / legacy push quarantine).
func HasNonHoldRelayQuarantineTx(ctx context.Context, tx *sql.Tx, projectID int64) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, direction FROM federation_quarantine WHERE project_id=$1 AND skipped_at IS NULL`, projectID)
	if err != nil {
		return false, err
	}
	type qRow struct {
		id        int64
		direction string
	}
	var open []qRow
	for rows.Next() {
		var r qRow
		if err := rows.Scan(&r.id, &r.direction); err != nil {
			_ = rows.Close()
			return false, err
		}
		open = append(open, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	if len(open) == 0 {
		return false, nil
	}
	var rawConfig sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT relay_config FROM federation_bindings WHERE project_id=$1 AND role='spoke'`, projectID).Scan(&rawConfig)
	if errors.Is(err, sql.ErrNoRows) || !rawConfig.Valid || strings.TrimSpace(rawConfig.String) == "" {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var cfg db.RelayBindingConfig
	if err := json.Unmarshal([]byte(rawConfig.String), &cfg); err != nil || cfg.BindingUID == "" {
		return true, nil
	}
	for _, r := range open {
		if r.direction != string(db.FederationQuarantineDirectionPush) {
			return true, nil
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE key=$1)`, db.RelayPushHoldKey(cfg.BindingUID, r.id)).Scan(&exists); err != nil {
			return false, err
		}
		if !exists {
			return true, nil
		}
	}
	return false, nil
}

// DeleteRelayPushHoldsByBindingTx deletes all RelayPushHold metadata keys for
// bindingUID when its relay binding state is discarded.
func DeleteRelayPushHoldsByBindingTx(ctx context.Context, tx db.Transaction, bindingUID string) error {
	prefix := db.RelayPushHoldPrefixForBinding(bindingUID)
	_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key LIKE $1 ESCAPE '\'`, metaLikePattern(prefix))
	return err
}

// DeleteRelayPushHoldsByProjectTx deletes all RelayPushHold metadata keys
// referencing projectUID when a project UID is retired.
func DeleteRelayPushHoldsByProjectTx(ctx context.Context, tx *sql.Tx, projectUID string) error {
	prefix := db.RelayPushHoldMetadataPrefix
	rows, err := tx.QueryContext(ctx, `SELECT key, value FROM meta WHERE key LIKE $1 ESCAPE '\'`, metaLikePattern(prefix))
	if err != nil {
		return err
	}
	var toDelete []string
	for rows.Next() {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			_ = rows.Close()
			return err
		}
		var hold db.RelayPushHold
		if json.Unmarshal([]byte(raw), &hold) == nil && hold.ProjectUID == projectUID {
			toDelete = append(toDelete, key)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, key := range toDelete {
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, key); err != nil {
			return err
		}
	}
	return nil
}

// CountUnaccountedRelayPushHoldEnvelopesTx counts locally originated held
// envelopes from earlier reset epochs (not already present in currentEpoch's
// outbox) that still lack a root attribution receipt.
func CountUnaccountedRelayPushHoldEnvelopesTx(ctx context.Context, tx *sql.Tx, projectUID, bindingUID string, currentEpoch int64, originInstanceUID string) (int64, error) {
	holds, err := ActiveRelayPushHoldsTx(ctx, tx, bindingUID)
	if err != nil || len(holds) == 0 {
		return 0, err
	}
	seen := map[string]bool{}
	var count int64
	for _, hold := range holds {
		if hold.ResetEpoch == currentEpoch {
			continue
		}
		for _, env := range hold.Envelopes {
			if seen[env.SourceUID] || len(env.Path) == 0 || env.Path[0] != originInstanceUID {
				continue
			}
			seen[env.SourceUID] = true
			var inCurrentOutbox bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND source_uid=$4)`, bindingUID, db.RelayStreamEvent, currentEpoch, env.SourceUID).Scan(&inCurrentOutbox); err != nil {
				return 0, err
			}
			if inCurrentOutbox {
				continue
			}
			var receipted bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_event_provenance WHERE project_uid=$1 AND event_uid=$2 AND content_hash=$3)`, projectUID, env.SourceUID, env.SourceHash).Scan(&receipted); err != nil {
				return 0, err
			}
			if !receipted {
				count++
			}
		}
	}
	return count, nil
}

func loadUnackedRelayEventOutboxTx(ctx context.Context, tx *sql.Tx, bindingUID string, epoch, afterID int64) ([]db.RelayEnvelope, error) {
	rows, err := tx.QueryContext(ctx, `SELECT envelope FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND acknowledged=0 AND id>$4 ORDER BY id ASC`, bindingUID, db.RelayStreamEvent, epoch, afterID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []db.RelayEnvelope
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var env db.RelayEnvelope
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			return nil, err
		}
		out = append(out, env)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, rows.Close()
}

func putRelayPushHoldMetaTx(ctx context.Context, tx db.Transaction, hold db.RelayPushHold) error {
	raw, err := json.Marshal(hold)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, db.RelayPushHoldKey(hold.BindingUID, hold.QuarantineID), string(raw))
	return err
}

func scanQuarantineTx(row interface{ Scan(...any) error }) (db.FederationQuarantine, error) {
	var q db.FederationQuarantine
	var direction, rawUIDs, createdAt string
	var skippedAt, skippedBy, skipReason sql.NullString
	err := row.Scan(&q.ID, &q.ProjectID, &direction, &q.FirstEventID, &q.LastEventID, &rawUIDs, &q.Error, &createdAt, &skippedAt, &skippedBy, &skipReason)
	if errors.Is(err, sql.ErrNoRows) {
		return db.FederationQuarantine{}, db.ErrNotFound
	}
	if err != nil {
		return db.FederationQuarantine{}, err
	}
	q.Direction = db.FederationQuarantineDirection(direction)
	if err := json.Unmarshal([]byte(rawUIDs), &q.EventUIDs); err != nil {
		return db.FederationQuarantine{}, err
	}
	if q.EventUIDs == nil {
		q.EventUIDs = []string{}
	}
	t, err := parseHoldTime(createdAt)
	if err != nil {
		return db.FederationQuarantine{}, err
	}
	q.CreatedAt = t
	if skippedAt.Valid {
		st, err := parseHoldTime(skippedAt.String)
		if err != nil {
			return db.FederationQuarantine{}, err
		}
		q.SkippedAt = &st
	}
	if skippedBy.Valid {
		q.SkippedBy = &skippedBy.String
	}
	if skipReason.Valid {
		q.SkipReason = &skipReason.String
	}
	return q, nil
}

func parseHoldTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("parse quarantine timestamp %q", s)
}

func mergeHoldEnvelopes(existing, added []db.RelayEnvelope) ([]db.RelayEnvelope, []string, int64) {
	byUID := make(map[string]db.RelayEnvelope, len(existing)+len(added))
	for _, env := range existing {
		byUID[env.SourceUID] = env
	}
	for _, env := range added {
		if _, ok := byUID[env.SourceUID]; !ok {
			byUID[env.SourceUID] = env
		}
	}
	merged := slices.Collect(maps.Values(byUID))
	slices.SortFunc(merged, func(a, b db.RelayEnvelope) int {
		if a.Epoch != b.Epoch {
			if a.Epoch < b.Epoch {
				return -1
			}
			return 1
		}
		if a.Sequence < b.Sequence {
			return -1
		}
		if a.Sequence > b.Sequence {
			return 1
		}
		return strings.Compare(a.SourceUID, b.SourceUID)
	})
	uids := make([]string, len(merged))
	var maxSeq int64
	for i, env := range merged {
		uids[i] = env.SourceUID
		if env.Sequence > maxSeq {
			maxSeq = env.Sequence
		}
	}
	return merged, uids, maxSeq
}

func mergeSubjects(a, b []string) []string {
	set := make(map[string]bool, len(a)+len(b))
	for _, s := range a {
		if s != "" {
			set[s] = true
		}
	}
	for _, s := range b {
		if s != "" {
			set[s] = true
		}
	}
	out := slices.Collect(maps.Keys(set))
	slices.Sort(out)
	return out
}

const quarantineSelectCols = `SELECT id, project_id, direction, first_event_id, last_event_id, event_uids, error, created_at, skipped_at, skipped_by, skip_reason FROM federation_quarantine`

// HoldRelayPushQuarantineTx records a new per-task push hold (or merges into
// an existing active hold sharing a subject) inside the caller's fenced relay
// transaction, keeping healthy outbox rows untouched and sendable.
func HoldRelayPushQuarantineTx(ctx context.Context, tx *sql.Tx, projectUID string, p db.HoldRelayPushQuarantineParams, supersededBoundary int64) (db.FederationQuarantine, db.RelayPushHold, error) {
	if p.ProjectID <= 0 || p.BindingUID == "" || p.ResetEpoch <= 0 || strings.TrimSpace(p.Error) == "" {
		return db.FederationQuarantine{}, db.RelayPushHold{}, fmt.Errorf("%w: invalid relay push hold parameters", db.ErrFederationIngestValidation)
	}
	outbox, err := loadUnackedRelayEventOutboxTx(ctx, tx, p.BindingUID, p.ResetEpoch, supersededBoundary)
	if err != nil {
		return db.FederationQuarantine{}, db.RelayPushHold{}, err
	}
	explicit := make(map[int64]bool, len(p.ExplicitSequences))
	for _, seq := range p.ExplicitSequences {
		explicit[seq] = true
	}
	subjects, matched, err := ExpandRelaySubjectGroup(outbox, p.SeedSubjects, explicit)
	if err != nil {
		return db.FederationQuarantine{}, db.RelayPushHold{}, err
	}
	if len(matched) == 0 {
		return db.FederationQuarantine{}, db.RelayPushHold{}, db.ErrNotFound
	}
	existingHolds, err := ActiveRelayPushHoldsTx(ctx, tx, p.BindingUID)
	if err != nil {
		return db.FederationQuarantine{}, db.RelayPushHold{}, err
	}
	subjectSet := make(map[string]bool, len(subjects))
	for _, s := range subjects {
		subjectSet[s] = true
	}
	matchedUIDSet := make(map[string]bool, len(matched))
	for _, env := range matched {
		matchedUIDSet[env.SourceUID] = true
	}
	for _, h := range existingHolds {
		overlap := false
		for _, s := range h.Subjects {
			if subjectSet[s] {
				overlap = true
				break
			}
		}
		if !overlap {
			for _, env := range h.Envelopes {
				if matchedUIDSet[env.SourceUID] {
					overlap = true
					break
				}
			}
		}
		if !overlap {
			continue
		}
		// Merge into this existing active hold so follow-up events on the same
		// task group do not create duplicate quarantine rows.
		mergedEnvs, mergedUIDs, maxSeq := mergeHoldEnvelopes(h.Envelopes, matched)
		h.Subjects = mergeSubjects(h.Subjects, subjects)
		h.Envelopes = mergedEnvs
		encodedUIDs, err := json.Marshal(mergedUIDs)
		if err != nil {
			return db.FederationQuarantine{}, db.RelayPushHold{}, err
		}
		q, err := scanQuarantineTx(tx.QueryRowContext(ctx, quarantineSelectCols+` WHERE id=$1 AND project_id=$2 AND skipped_at IS NULL`, h.QuarantineID, p.ProjectID))
		if err != nil {
			return db.FederationQuarantine{}, db.RelayPushHold{}, err
		}
		lastID := max(q.LastEventID, maxSeq)
		if _, err := tx.ExecContext(ctx, `UPDATE federation_quarantine SET last_event_id=$1, event_uids=$2 WHERE id=$3 AND project_id=$4 AND skipped_at IS NULL`, lastID, string(encodedUIDs), h.QuarantineID, p.ProjectID); err != nil {
			return db.FederationQuarantine{}, db.RelayPushHold{}, err
		}
		if err := putRelayPushHoldMetaTx(ctx, tx, h); err != nil {
			return db.FederationQuarantine{}, db.RelayPushHold{}, err
		}
		q, err = scanQuarantineTx(tx.QueryRowContext(ctx, quarantineSelectCols+` WHERE id=$1 AND project_id=$2`, h.QuarantineID, p.ProjectID))
		return q, h, err
	}

	uids := make([]string, len(matched))
	for i, env := range matched {
		uids[i] = env.SourceUID
	}
	encodedUIDs, err := json.Marshal(uids)
	if err != nil {
		return db.FederationQuarantine{}, db.RelayPushHold{}, err
	}
	nowStr := strings.TrimSpace(p.Now)
	if nowStr == "" {
		nowStr = time.Now().UTC().Format(time.RFC3339Nano)
	}
	firstSeq := matched[0].Sequence
	lastSeq := matched[len(matched)-1].Sequence
	if _, err := tx.ExecContext(ctx, `INSERT INTO federation_quarantine(
		project_id,direction,first_event_id,last_event_id,event_uids,error,created_at
	) SELECT $1,$2,$3,$4,$5,$6,$7
	WHERE EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1)
	ON CONFLICT(project_id,direction,first_event_id) WHERE skipped_at IS NULL DO NOTHING`,
		p.ProjectID, string(db.FederationQuarantineDirectionPush), firstSeq, lastSeq, string(encodedUIDs), p.Error, nowStr,
	); err != nil {
		return db.FederationQuarantine{}, db.RelayPushHold{}, err
	}
	q, err := scanQuarantineTx(tx.QueryRowContext(ctx, quarantineSelectCols+` WHERE project_id=$1 AND direction=$2 AND first_event_id=$3 AND skipped_at IS NULL`, p.ProjectID, string(db.FederationQuarantineDirectionPush), firstSeq))
	if err != nil {
		return db.FederationQuarantine{}, db.RelayPushHold{}, err
	}
	hold := db.RelayPushHold{
		QuarantineID: q.ID,
		BindingUID:   p.BindingUID,
		ProjectUID:   projectUID,
		ResetEpoch:   p.ResetEpoch,
		Subjects:     subjects,
		Envelopes:    matched,
	}
	if err := putRelayPushHoldMetaTx(ctx, tx, hold); err != nil {
		return db.FederationQuarantine{}, db.RelayPushHold{}, err
	}
	return q, hold, nil
}

// AbsorbHeldRelayOutboxEventsTx absorbs any new unacknowledged outbox rows
// that share a subject with an active push hold into that hold before
// PendingRelayDeliveries marks them emitted.
func AbsorbHeldRelayOutboxEventsTx(ctx context.Context, tx *sql.Tx, projectID int64, bindingUID string, epoch, supersededBoundary int64) (int, error) {
	holds, err := ActiveRelayPushHoldsTx(ctx, tx, bindingUID)
	if err != nil || len(holds) == 0 {
		return 0, err
	}
	outbox, err := loadUnackedRelayEventOutboxTx(ctx, tx, bindingUID, epoch, supersededBoundary)
	if err != nil || len(outbox) == 0 {
		return 0, err
	}
	heldUIDs := map[string]bool{}
	for _, h := range holds {
		for _, env := range h.Envelopes {
			heldUIDs[env.SourceUID] = true
		}
	}
	unheld := make([]db.RelayEnvelope, 0, len(outbox))
	for _, env := range outbox {
		if !heldUIDs[env.SourceUID] {
			unheld = append(unheld, env)
		}
	}
	if len(unheld) == 0 {
		return 0, nil
	}
	totalAbsorbed := 0
	for {
		absorbedThisPass := 0
		for i := range holds {
			if len(unheld) == 0 {
				break
			}
			subjects, matched, err := ExpandRelaySubjectGroup(unheld, holds[i].Subjects, nil)
			if err != nil {
				return totalAbsorbed, err
			}
			if len(matched) == 0 {
				continue
			}
			mergedEnvs, mergedUIDs, maxSeq := mergeHoldEnvelopes(holds[i].Envelopes, matched)
			holds[i].Subjects = mergeSubjects(holds[i].Subjects, subjects)
			holds[i].Envelopes = mergedEnvs
			encodedUIDs, err := json.Marshal(mergedUIDs)
			if err != nil {
				return totalAbsorbed, err
			}
			var prevLast int64
			if err := tx.QueryRowContext(ctx, `SELECT last_event_id FROM federation_quarantine WHERE id=$1 AND project_id=$2 AND skipped_at IS NULL`, holds[i].QuarantineID, projectID).Scan(&prevLast); err != nil {
				return totalAbsorbed, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE federation_quarantine SET last_event_id=$1, event_uids=$2 WHERE id=$3 AND project_id=$4 AND skipped_at IS NULL`, max(prevLast, maxSeq), string(encodedUIDs), holds[i].QuarantineID, projectID); err != nil {
				return totalAbsorbed, err
			}
			if err := putRelayPushHoldMetaTx(ctx, tx, holds[i]); err != nil {
				return totalAbsorbed, err
			}
			newlyHeld := make(map[string]bool, len(matched))
			for _, env := range matched {
				newlyHeld[env.SourceUID] = true
			}
			unheld = slices.DeleteFunc(unheld, func(env db.RelayEnvelope) bool { return newlyHeld[env.SourceUID] })
			absorbedThisPass += len(matched)
			totalAbsorbed += len(matched)
		}
		if absorbedThisPass == 0 {
			break
		}
	}
	return totalAbsorbed, nil
}

// ReleaseRelayPushHoldTx removes a push hold when its quarantine is retried.
// If the hold's original outbox rows are still unbypassed in currentEpoch, they
// stay in place with their original sequence numbers and digests; otherwise
// requeueFn re-queues them at the end of currentEpoch's outbox.
func ReleaseRelayPushHoldTx(
	ctx context.Context,
	tx *sql.Tx,
	bindingUID string,
	currentEpoch int64,
	quarantineID int64,
	requeueFn func(ctx context.Context, tx *sql.Tx, hold db.RelayPushHold) error,
) error {
	key := db.RelayPushHoldKey(bindingUID, quarantineID)
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var hold db.RelayPushHold
	if err := json.Unmarshal([]byte(raw), &hold); err != nil {
		return fmt.Errorf("decode relay push hold: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, key); err != nil {
		return err
	}
	if len(hold.Envelopes) == 0 {
		return nil
	}
	var ackThrough int64
	if err := tx.QueryRowContext(ctx, `SELECT acknowledged_through FROM federation_relay_cursors WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3`, bindingUID, db.RelayStreamEvent, currentEpoch).Scan(&ackThrough); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	inPlace := hold.ResetEpoch == currentEpoch
	if inPlace {
		for _, env := range hold.Envelopes {
			if env.Sequence <= ackThrough {
				inPlace = false
				break
			}
			var existingID int64
			var ack int
			err := tx.QueryRowContext(ctx, `SELECT id, acknowledged FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND source_uid=$4`, bindingUID, db.RelayStreamEvent, currentEpoch, env.SourceUID).Scan(&existingID, &ack)
			if err != nil || existingID != env.Sequence || ack != 0 {
				inPlace = false
				break
			}
		}
	}
	if inPlace {
		return nil
	}
	// Delete any old unacknowledged outbox rows for these source UIDs in both
	// the hold's original epoch and the current epoch so no ghost row lingers.
	for _, env := range hold.Envelopes {
		for _, ep := range []int64{hold.ResetEpoch, currentEpoch} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND source_uid=$4 AND acknowledged=0`, bindingUID, db.RelayStreamEvent, ep, env.SourceUID); err != nil {
				return err
			}
		}
	}
	return requeueFn(ctx, tx, hold)
}

// HasSendableRelayOutboxEventsTx reports whether bindingUID has at least one
// unacknowledged, non-held event outbox row above supersededBoundary in epoch.
func HasSendableRelayOutboxEventsTx(ctx context.Context, tx *sql.Tx, bindingUID string, epoch, supersededBoundary int64) (bool, error) {
	heldUIDs, err := HeldRelaySourceUIDsTx(ctx, tx, bindingUID)
	if err != nil {
		return false, err
	}
	if len(heldUIDs) == 0 {
		var exists bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND acknowledged=0 AND id>$4)`, bindingUID, db.RelayStreamEvent, epoch, supersededBoundary).Scan(&exists)
		return exists, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT source_uid FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND acknowledged=0 AND id>$4 ORDER BY id ASC LIMIT $5`, bindingUID, db.RelayStreamEvent, epoch, supersededBoundary, len(heldUIDs)+1)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return false, err
		}
		if !heldUIDs[uid] {
			return true, nil
		}
	}
	return false, rows.Err()
}

// ReopenedRelayIssuesAfterTx checks unacknowledged non-held event outbox rows
// after afterSeq for any issue.reopened matching closedIssues, expanding to a
// fixed point if intermediate issue.closed events inside the extended span
// also reopen further in the queue.
func ReopenedRelayIssuesAfterTx(ctx context.Context, tx *sql.Tx, bindingUID string, epoch, afterSeq int64, closedIssues []string) (db.RelayTrailingReopenSpan, error) {
	if len(closedIssues) == 0 {
		return db.RelayTrailingReopenSpan{}, nil
	}
	heldUIDs, err := HeldRelaySourceUIDsTx(ctx, tx, bindingUID)
	if err != nil {
		return db.RelayTrailingReopenSpan{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, source_uid, envelope FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND acknowledged=0 AND id>$4 ORDER BY id ASC`, bindingUID, db.RelayStreamEvent, epoch, afterSeq)
	if err != nil {
		return db.RelayTrailingReopenSpan{}, err
	}
	type tailRow struct {
		seq       int64
		sourceUID string
		evType    string
		issueUID  string
	}
	var tail []tailRow
	for rows.Next() {
		var seq int64
		var sourceUID, raw string
		if err := rows.Scan(&seq, &sourceUID, &raw); err != nil {
			_ = rows.Close()
			return db.RelayTrailingReopenSpan{}, err
		}
		if heldUIDs[sourceUID] {
			continue
		}
		var env db.RelayEnvelope
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			_ = rows.Close()
			return db.RelayTrailingReopenSpan{}, err
		}
		source, err := db.DecodeRelaySourceEvent(env.Body)
		if err != nil {
			_ = rows.Close()
			return db.RelayTrailingReopenSpan{}, err
		}
		issueUID := ""
		if source.IssueUID != nil {
			issueUID = *source.IssueUID
		}
		tail = append(tail, tailRow{seq: seq, sourceUID: sourceUID, evType: source.Type, issueUID: issueUID})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return db.RelayTrailingReopenSpan{}, err
	}
	if err := rows.Close(); err != nil {
		return db.RelayTrailingReopenSpan{}, err
	}
	if len(tail) == 0 {
		return db.RelayTrailingReopenSpan{}, nil
	}

	seedClosed := make(map[string]bool, len(closedIssues))
	for _, uid := range closedIssues {
		if uid != "" {
			seedClosed[uid] = true
		}
	}
	crossed := map[string]bool{}
	var lastSeq int64
	for _, row := range tail {
		if row.evType == "issue.reopened" && seedClosed[row.issueUID] {
			crossed[row.issueUID] = true
			if row.seq > lastSeq {
				lastSeq = row.seq
			}
		}
	}
	if lastSeq == 0 {
		return db.RelayTrailingReopenSpan{}, nil
	}
	// Fixed point: any unmatched issue.closed inside (afterSeq, lastSeq] that
	// reopens after lastSeq extends the required atomic span.
	for {
		openInTail := make(map[string]bool)
		maps.Copy(openInTail, seedClosed)
		for _, row := range tail {
			if row.seq > lastSeq {
				break
			}
			if row.issueUID == "" {
				continue
			}
			switch row.evType {
			case "issue.closed":
				openInTail[row.issueUID] = true
			case "issue.reopened":
				delete(openInTail, row.issueUID)
			}
		}
		extended := lastSeq
		for _, row := range tail {
			if row.seq <= lastSeq {
				continue
			}
			if row.evType == "issue.reopened" && openInTail[row.issueUID] {
				crossed[row.issueUID] = true
				if row.seq > extended {
					extended = row.seq
				}
			}
		}
		if extended == lastSeq {
			break
		}
		lastSeq = extended
	}
	extraCount := 0
	lastSourceUID := ""
	for _, row := range tail {
		if row.seq <= lastSeq {
			extraCount++
			if row.seq == lastSeq {
				lastSourceUID = row.sourceUID
			}
		}
	}
	issueUIDs := slices.Collect(maps.Keys(crossed))
	slices.Sort(issueUIDs)
	return db.RelayTrailingReopenSpan{
		LastSequence:  lastSeq,
		LastSourceUID: lastSourceUID,
		ExtraCount:    extraCount,
		IssueUIDs:     issueUIDs,
	}, nil
}

// DeferRelayOutboxGroupTx moves the connected subject group of seedSubjects
// from its current unacknowledged position to the tail of federation_relay_outbox
// at epoch so an oversized cross-page close/reopen span can be sent atomically
// after unrelated healthy tasks finish.
func DeferRelayOutboxGroupTx(
	ctx context.Context,
	tx *sql.Tx,
	bindingUID string,
	epoch, supersededBoundary int64,
	seedSubjects []string,
	requeueFn func(ctx context.Context, tx *sql.Tx, envelopes []db.RelayEnvelope) error,
) (int, error) {
	if len(seedSubjects) == 0 {
		return 0, nil
	}
	var ackThrough int64
	if err := tx.QueryRowContext(ctx, `SELECT acknowledged_through FROM federation_relay_cursors WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3`, bindingUID, db.RelayStreamEvent, epoch).Scan(&ackThrough); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	heldUIDs, err := HeldRelaySourceUIDsTx(ctx, tx, bindingUID)
	if err != nil {
		return 0, err
	}
	outbox, err := loadUnackedRelayEventOutboxTx(ctx, tx, bindingUID, epoch, max(supersededBoundary, ackThrough))
	if err != nil {
		return 0, err
	}
	unheld := make([]db.RelayEnvelope, 0, len(outbox))
	for _, env := range outbox {
		if !heldUIDs[env.SourceUID] {
			unheld = append(unheld, env)
		}
	}
	if len(unheld) == 0 {
		return 0, nil
	}
	_, matched, err := ExpandRelaySubjectGroup(unheld, seedSubjects, nil)
	if err != nil {
		return 0, err
	}
	if len(matched) == 0 {
		return 0, nil
	}
	if len(matched) >= len(unheld) {
		return 0, fmt.Errorf("%w: close/reopen span covers all %d pending events and exceeds the single-batch limit", db.ErrFederationIngestValidation, len(unheld))
	}
	for _, env := range matched {
		res, err := tx.ExecContext(ctx, `DELETE FROM federation_relay_outbox WHERE id=$1 AND binding_uid=$2 AND stream=$3 AND reset_epoch=$4 AND acknowledged=0`, env.Sequence, bindingUID, db.RelayStreamEvent, epoch)
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		if n != 1 {
			return 0, fmt.Errorf("%w: relay outbox row %d changed before deferral", db.ErrFederationIngestValidation, env.Sequence)
		}
	}
	if err := requeueFn(ctx, tx, matched); err != nil {
		return 0, err
	}
	return len(matched), nil
}

// RelayPushHoldIDString formats a quarantine ID consistently.
func RelayPushHoldIDString(id int64) string {
	return strconv.FormatInt(id, 10)
}
