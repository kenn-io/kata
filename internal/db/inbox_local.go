package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
)

// MetaKeyInboxProjectUID stores the daemon-local Inbox project UID in meta.
// Storing the Inbox choice in meta keeps it off every federated project
// metadata stream while preserving at-most-one Inbox per daemon and surviving
// JSONL backup/restore cutovers.
const MetaKeyInboxProjectUID = "inbox_project_uid"

// ProjectInboxRoleMetadataKey is the legacy project metadata key surfaced for
// the daemon-local Inbox ("role":"inbox"). Other values under "role" remain
// ordinary replicated project metadata.
const ProjectInboxRoleMetadataKey = "role"

// ProjectInboxUpdatedEventType records a daemon-local Inbox designation change.
// It never replicates across federation or relays and never creates root
// attribution receipts.
const ProjectInboxUpdatedEventType = "project.inbox_updated"

// ErrInvalidInboxDesignation is returned when an HTTP metadata patch tries to
// combine changing or clearing the local Inbox with other metadata keys.
var ErrInvalidInboxDesignation = errors.New("inbox designation cannot be combined with other metadata changes")

// IsProjectInboxRoleValue reports whether raw decodes to the JSON string "inbox".
func IsProjectInboxRoleValue(raw jsontext.Value) bool {
	var s string
	return len(raw) > 0 && json.Unmarshal(raw, &s) == nil && s == "inbox"
}

// ProjectHasInboxRole reports whether metadata carries role:"inbox".
func ProjectHasInboxRole(metadata JSONBlob) bool {
	if len(metadata) == 0 || string(metadata) == "{}" {
		return false
	}
	m := map[string]jsontext.Value{}
	if err := json.Unmarshal([]byte(metadata), &m); err != nil {
		return false
	}
	return IsProjectInboxRoleValue(m[ProjectInboxRoleMetadataKey])
}

type inboxQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type inboxExec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// EffectiveInboxProjectUIDSubquery returns a scalar SQL expression resolving
// the daemon-local Inbox project UID within a single statement snapshot.
func EffectiveInboxProjectUIDSubquery(postgres bool) string {
	legacy := `(SELECT CASE WHEN COUNT(*) = 1 THEN COALESCE(MAX(uid), '') ELSE '' END FROM (SELECT uid FROM projects WHERE json_extract(metadata, '$.role') = 'inbox' LIMIT 2) AS legacy)`
	if postgres {
		legacy = `(SELECT CASE WHEN COUNT(*) = 1 THEN COALESCE(MAX(uid), '') ELSE '' END FROM (SELECT uid FROM projects WHERE metadata::jsonb ->> 'role' = 'inbox' LIMIT 2) AS legacy)`
	}
	return `COALESCE((SELECT value FROM meta WHERE key = '` + MetaKeyInboxProjectUID + `'), ` + legacy + `)`
}

// EffectiveInboxProjectUID returns the daemon's local Inbox project UID.
// Once MetaKeyInboxProjectUID exists in meta it is authoritative (an empty
// string means no Inbox is designated). For pre-upgrade databases where the
// meta key has not been written yet, it falls back to a unique legacy
// role:"inbox" row in projects.metadata; if two or more legacy rows conflict,
// it returns "" so callers require an explicit re-designation.
func EffectiveInboxProjectUID(ctx context.Context, q inboxQuery, postgres bool) (string, error) {
	var uid string
	err := q.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, MetaKeyInboxProjectUID).Scan(&uid)
	if err == nil {
		return uid, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read local inbox project uid: %w", err)
	}
	legacySQL := `SELECT CASE WHEN COUNT(*) = 1 THEN COALESCE(MAX(uid), '') ELSE '' END
FROM (SELECT uid FROM projects WHERE json_extract(metadata, '$.role') = 'inbox' LIMIT 2) AS legacy`
	if postgres {
		legacySQL = `SELECT CASE WHEN COUNT(*) = 1 THEN COALESCE(MAX(uid), '') ELSE '' END
FROM (SELECT uid FROM projects WHERE metadata::jsonb ->> 'role' = 'inbox' LIMIT 2) AS legacy`
	}
	if err := q.QueryRowContext(ctx, legacySQL).Scan(&uid); err != nil {
		return "", fmt.Errorf("read legacy inbox project: %w", err)
	}
	return uid, nil
}

// SetInboxProjectUIDTx records the daemon-local Inbox project UID (or "" when
// cleared) in meta.
func SetInboxProjectUIDTx(ctx context.Context, exec inboxExec, uid string) error {
	_, err := exec.ExecContext(ctx,
		`INSERT INTO meta(key, value) VALUES($1, $2) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		MetaKeyInboxProjectUID, uid)
	if err != nil {
		return fmt.Errorf("set local inbox project uid: %w", err)
	}
	return nil
}

// ClearInboxProjectUIDIfMatchTx clears meta[MetaKeyInboxProjectUID] when it
// currently points to uid (e.g. on project purge). If the purged project also
// carried a legacy role:"inbox" before meta was initialized, it pins meta to ""
// so another ambiguous legacy row is never silently promoted.
func ClearInboxProjectUIDIfMatchTx(ctx context.Context, exec inboxExec, uid string, hadLegacyInbox bool) error {
	if _, err := exec.ExecContext(ctx,
		`UPDATE meta SET value = '' WHERE key = $1 AND value = $2`,
		MetaKeyInboxProjectUID, uid); err != nil {
		return fmt.Errorf("clear local inbox project uid: %w", err)
	}
	if hadLegacyInbox {
		if _, err := exec.ExecContext(ctx,
			`INSERT INTO meta(key, value) VALUES($1, '') ON CONFLICT(key) DO NOTHING`,
			MetaKeyInboxProjectUID); err != nil {
			return fmt.Errorf("pin cleared legacy inbox project uid: %w", err)
		}
	}
	return nil
}

// EnsureInboxProjectUIDInitializedTx records curUID in meta only when
// MetaKeyInboxProjectUID has not been written yet. Call this before stripping
// a legacy role:"inbox" column value so a single legacy Inbox is preserved and
// an ambiguous dual-Inbox state ("") never promotes a surviving legacy row.
func EnsureInboxProjectUIDInitializedTx(ctx context.Context, exec inboxExec, curUID string) error {
	if _, err := exec.ExecContext(ctx,
		`INSERT INTO meta(key, value) VALUES($1, $2) ON CONFLICT(key) DO NOTHING`,
		MetaKeyInboxProjectUID, curUID); err != nil {
		return fmt.Errorf("initialize local inbox project uid: %w", err)
	}
	return nil
}

// ReplaceInboxProjectUIDTx updates meta[MetaKeyInboxProjectUID] when a
// project's UID is rewritten during federation adoption.
func ReplaceInboxProjectUIDTx(ctx context.Context, exec inboxExec, oldUID, newUID string) error {
	if _, err := exec.ExecContext(ctx,
		`UPDATE meta SET value = $1 WHERE key = $2 AND value = $3`,
		newUID, MetaKeyInboxProjectUID, oldUID); err != nil {
		return fmt.Errorf("replace local inbox project uid: %w", err)
	}
	return nil
}

// MarshalProjectInboxDiffPayload builds the event payload for a local
// project.inbox_updated event.
func MarshalProjectInboxDiffPayload(from, to jsontext.Value, newRevision int64) (string, error) {
	type keyDiffPayload struct {
		From jsontext.Value `json:"from"`
		To   jsontext.Value `json:"to"`
	}
	payload, err := json.Marshal(struct {
		Diff        map[string]keyDiffPayload `json:"diff"`
		RevisionNew int64                     `json:"revision_new"`
	}{
		Diff: map[string]keyDiffPayload{
			ProjectInboxRoleMetadataKey: {From: from, To: to},
		},
		RevisionNew: newRevision,
	})
	if err != nil {
		return "", fmt.Errorf("marshal project inbox event payload: %w", err)
	}
	return string(payload), nil
}

// StripLegacyInboxRole removes role:"inbox" from metadata while leaving
// unrelated role values (such as role:"archive") and other keys untouched.
func StripLegacyInboxRole(metadata JSONBlob) (JSONBlob, bool, error) {
	if len(metadata) == 0 || string(metadata) == "{}" {
		return "{}", false, nil
	}
	m := map[string]jsontext.Value{}
	if err := json.Unmarshal([]byte(metadata), &m); err != nil {
		return "", false, fmt.Errorf("decode project metadata: %w", err)
	}
	if !IsProjectInboxRoleValue(m[ProjectInboxRoleMetadataKey]) {
		return metadata, false, nil
	}
	delete(m, ProjectInboxRoleMetadataKey)
	if len(m) == 0 {
		return "{}", true, nil
	}
	encoded, err := json.Marshal(m, json.Deterministic(true))
	if err != nil {
		return "", false, fmt.Errorf("marshal project metadata: %w", err)
	}
	return JSONBlob(encoded), true, nil
}

// FederatedProjectMetadata returns project metadata with any legacy local-only
// role:"inbox" removed so federation baselines, adoptions, and empty-project
// checks never export local Inbox designations.
func FederatedProjectMetadata(metadata JSONBlob) (JSONBlob, error) {
	cleaned, _, err := StripLegacyInboxRole(metadata)
	return cleaned, err
}

// OverlayLocalInboxMetadata projects the daemon-local Inbox designation onto
// p.Metadata for API and UI readers without mutating stored projects.metadata.
// If p is the local Inbox it sets role:"inbox"; otherwise it strips any stale
// legacy role:"inbox" while preserving unrelated role values.
func OverlayLocalInboxMetadata(p *Project, inboxUID string) {
	if p == nil {
		return
	}
	m := map[string]jsontext.Value{}
	if len(p.Metadata) > 0 && string(p.Metadata) != "{}" {
		if err := json.Unmarshal([]byte(p.Metadata), &m); err != nil {
			return
		}
	}
	if inboxUID != "" && p.UID == inboxUID {
		m[ProjectInboxRoleMetadataKey] = jsontext.Value(`"inbox"`)
	} else if IsProjectInboxRoleValue(m[ProjectInboxRoleMetadataKey]) {
		delete(m, ProjectInboxRoleMetadataKey)
	} else {
		return
	}
	if len(m) == 0 {
		p.Metadata = "{}"
		return
	}
	if encoded, err := json.Marshal(m, json.Deterministic(true)); err == nil {
		p.Metadata = JSONBlob(encoded)
	}
}

// stripLegacyInboxRoleFromMetadata omits a legacy role:"inbox" from a remote
// project.federation_enabled baseline while preserving any prior non-inbox role.
func stripLegacyInboxRoleFromMetadata(current, raw jsontext.Value) jsontext.Value {
	if len(raw) == 0 || string(raw) == "null" || string(raw) == "{}" {
		return raw
	}
	m := map[string]jsontext.Value{}
	if err := json.Unmarshal(raw, &m); err != nil || !IsProjectInboxRoleValue(m[ProjectInboxRoleMetadataKey]) {
		return raw
	}
	delete(m, ProjectInboxRoleMetadataKey)
	if len(current) > 0 && string(current) != "null" && string(current) != "{}" {
		prev := map[string]jsontext.Value{}
		if err := json.Unmarshal(current, &prev); err == nil {
			if prevRole, ok := prev[ProjectInboxRoleMetadataKey]; ok && len(prevRole) > 0 && prevRole.Kind() != jsontext.KindNull && !IsProjectInboxRoleValue(prevRole) {
				m[ProjectInboxRoleMetadataKey] = prevRole
			}
		}
	}
	encoded, err := json.Marshal(m, json.Deterministic(true))
	if err != nil {
		return raw
	}
	return encoded
}

// stripLegacyInboxRoleFromDiff ignores legacy role:"inbox" set/clear diffs from
// older peers while still applying non-inbox role replacements (e.g. "review").
func stripLegacyInboxRoleFromDiff(raw jsontext.Value) jsontext.Value {
	if len(raw) == 0 || string(raw) == "null" || string(raw) == "{}" {
		return raw
	}
	m := map[string]jsontext.Value{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return raw
	}
	roleEntry, ok := m[ProjectInboxRoleMetadataKey]
	if !ok {
		return raw
	}
	var change struct {
		From jsontext.Value `json:"from"`
		To   jsontext.Value `json:"to"`
	}
	if err := json.Unmarshal(roleEntry, &change); err != nil {
		return raw
	}
	fromInbox := IsProjectInboxRoleValue(change.From)
	toInbox := IsProjectInboxRoleValue(change.To)
	if !fromInbox && !toInbox {
		return raw
	}
	if toInbox || len(change.To) == 0 || change.To.Kind() == jsontext.KindNull {
		delete(m, ProjectInboxRoleMetadataKey)
	} else {
		rewritten, err := json.Marshal(struct {
			From jsontext.Value `json:"from"`
			To   jsontext.Value `json:"to"`
		}{From: jsontext.Value("null"), To: change.To})
		if err != nil {
			return raw
		}
		m[ProjectInboxRoleMetadataKey] = rewritten
	}
	encoded, err := json.Marshal(m, json.Deterministic(true))
	if err != nil {
		return raw
	}
	return encoded
}
