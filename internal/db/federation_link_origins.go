package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
)

// Both direct and relayed events can have the same foreign origin and signed
// ingress. Keep the local route outside the portable event and v1 receipt.
// Full backups preserve it alongside the proof. Project transfers do not.
const directLinkNamespace = "federation.direct_link"
const directLinkPrefix = directLinkNamespace + "."

// Only additions can be stripped by StripCrossProjectLinkAdditions. In
// particular a plain issue creation needs neither a marker nor a receipt read.
func mayAddLinks(kind string, payload jsontext.Value) bool {
	switch kind {
	case "issue.linked", "issue.links_changed":
		return true
	case "issue.created", "issue.snapshot":
		links := PayloadMap(payload)["links"]
		return len(links) > 0 && string(links) != "null" && string(links) != "[]"
	}
	return false
}

// DirectLinkMetadataKey names local transport evidence for a link event.
func DirectLinkMetadataKey(projectUID, eventUID string) string {
	return directLinkPrefix + projectUID + "." + eventUID
}

// RecordDirectLinkTx runs before issuing a fresh direct receipt. A prior
// receipt can outlive its compacted source. Reintroducing that source through
// a direct push must not reclassify an earlier relay acceptance.
func RecordDirectLinkTx(ctx context.Context, tx *sql.Tx, event RemoteEvent) error {
	if !mayAddLinks(event.Type, event.Payload) {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value)
		SELECT $1,$2 WHERE NOT EXISTS (SELECT 1 FROM federation_event_provenance
		WHERE project_uid=$3 AND event_uid=$4)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		DirectLinkMetadataKey(event.ProjectUID, event.EventUID), event.ContentHash, event.ProjectUID, event.EventUID)
	return err
}

type directPullKey struct{}

// WithDirectPull identifies a page fetched through the authenticated direct
// client. Generic remote inserts, relay deliveries and imports carry no flag.
func WithDirectPull(ctx context.Context, binding FederationBinding) context.Context {
	return context.WithValue(ctx, directPullKey{}, binding)
}

// RecordPulledDirectLinkTx checks the live binding at insertion time. Never
// infer an older event's route from the binding present during a later fold.
func RecordPulledDirectLinkTx(ctx context.Context, tx *sql.Tx, event RemoteEvent) error {
	binding, ok := ctx.Value(directPullKey{}).(FederationBinding)
	if !ok || binding.HubProjectUID != event.ProjectUID || !mayAddLinks(event.Type, event.Payload) {
		return nil
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value)
		SELECT $1,$2 FROM federation_bindings
		WHERE project_id=$3 AND role='spoke' AND enabled=1 AND relay_config IS NULL
		AND hub_url=$4 AND hub_project_id=$5 AND hub_project_uid=$6 AND bound_actor=$7
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		DirectLinkMetadataKey(event.ProjectUID, event.EventUID), event.ContentHash,
		binding.ProjectID, binding.HubURL, binding.HubProjectID, binding.HubProjectUID, binding.Actor)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ClearDirectLinksTx retires local route evidence with the project identity.
// A replacement restore also clears target-only marks before replaying meta.
func ClearDirectLinksTx(ctx context.Context, tx interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, projectUID string) error {
	prefix := directLinkNamespace
	if projectUID != "" {
		prefix += "." + projectUID
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key >= $1 AND key < $2`, prefix+".", prefix+"/")
	return err
}

// RelayLinkOrigins retains only the candidates needed to repeat a prepared
// fold's provenance check under the SQLite writer lock.
type RelayLinkOrigins struct {
	candidates [][3]string
	relayed    map[[2]string]bool
}

// RelaySourced reports whether this event's additions need relay filtering.
func (c RelayLinkOrigins) RelaySourced(event FoldEvent) bool {
	return c.relayed[[2]string{event.ProjectUID, event.UID}]
}

// LoadRelayLinkOrigins classifies only the link additions in this group fold.
func LoadRelayLinkOrigins(ctx context.Context, tx *sql.Tx, projectIDs []int64, events []FoldEvent, postgres bool) (RelayLinkOrigins, error) {
	var c RelayLinkOrigins
	for _, event := range events {
		if mayAddLinks(event.Type, event.Payload) {
			c.candidates = append(c.candidates, [3]string{event.ProjectUID, event.UID, event.OriginInstanceUID})
		}
	}
	return c.Reload(ctx, tx, projectIDs, postgres)
}

// Reload preserves the relay-spoke rule for every foreign event. Elsewhere
// a foreign-ingress receipt remains relay evidence unless a positive local
// direct marker matches that exact event and content. No enrollment history
// can be inferred from the grants that happen to be active today.
func (c RelayLinkOrigins) Reload(ctx context.Context, tx *sql.Tx, projectIDs []int64, postgres bool) (RelayLinkOrigins, error) {
	if len(c.candidates) == 0 {
		return c, nil
	}
	c.relayed = make(map[[2]string]bool)
	projects, err := json.Marshal(projectIDs)
	if err != nil {
		return c, err
	}
	// Drive indexed (project_uid,event_uid) lookups from bounded candidate
	// batches. SQLite's CROSS JOIN keeps the candidate list on the outside.
	const sqlite = `WITH candidates AS (
		SELECT value->>0 AS project_uid, value->>1 AS event_uid, value->>2 AS origin FROM json_each($1)
	), members AS (SELECT value AS id FROM json_each($2))`
	const pg = `WITH candidates AS (
		SELECT value->>0 AS project_uid, value->>1 AS event_uid, value->>2 AS origin FROM jsonb_array_elements($1::jsonb)
	), members AS (SELECT value::bigint AS id FROM jsonb_array_elements_text($2::jsonb))`
	const lookup = `
	SELECT c.project_uid, c.event_uid
	FROM candidates c CROSS JOIN projects p
	LEFT JOIN federation_bindings b ON b.project_id=p.id
	LEFT JOIN federation_event_provenance r ON r.project_uid=c.project_uid AND r.event_uid=c.event_uid
	WHERE p.uid=c.project_uid AND p.id IN (SELECT id FROM members)
	  AND c.origin<>(SELECT value FROM meta WHERE key='instance_uid')
	  AND ((b.role='spoke' AND b.relay_config IS NOT NULL) OR
	       (NOT EXISTS (SELECT 1 FROM meta m WHERE m.key=$3 || r.project_uid || '.' || r.event_uid AND m.value=r.content_hash)
	        AND `
	const foreign = `->>'ingress_instance_uid'<>(SELECT value FROM meta WHERE key='instance_uid')))`
	query := sqlite + lookup + "r.receipt" + foreign
	if postgres {
		query = pg + lookup + "r.receipt::jsonb" + foreign
	}
	for chunk := range slices.Chunk(c.candidates, 500) {
		raw, err := json.Marshal(chunk)
		if err != nil {
			return c, err
		}
		rows, err := tx.QueryContext(ctx, query, string(raw), string(projects), directLinkPrefix)
		if err != nil {
			return c, fmt.Errorf("classify relay link origins: %w", err)
		}
		for rows.Next() {
			var key [2]string
			if err := rows.Scan(&key[0], &key[1]); err != nil {
				_ = rows.Close()
				return c, err
			}
			c.relayed[key] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return c, err
		}
		if err := rows.Close(); err != nil {
			return c, err
		}
	}
	return c, nil
}
