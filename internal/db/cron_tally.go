package db

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kata/internal/metadata"
)

// CronTallyPrefix reserves project metadata for root-owned pruning evidence.
const CronTallyPrefix = "cron.tally."

// CronTallyCounts records deletion actions, not distinct lifetime runs.
type CronTallyCounts struct {
	Succeeded int64 `json:"succeeded"`
	Failed    int64 `json:"failed"`
	Cancelled int64 `json:"cancelled"`
	Unknown   int64 `json:"unknown"`
}

// CronTallyEntry starts tracking at the first prune that contributes to it.
// A resurrected run can contribute again, including under a different status.
type CronTallyEntry struct {
	Kind              string          `json:"kind"`
	UID               string          `json:"uid"`
	CoverageStartedAt time.Time       `json:"coverage_started_at"`
	LastPrunedAt      time.Time       `json:"last_pruned_at"`
	OldestCreatedAt   time.Time       `json:"oldest_created_at"`
	NewestCreatedAt   time.Time       `json:"newest_created_at"`
	Counts            CronTallyCounts `json:"counts"`
}

// CronTallyValue keeps a job and workflow with the same UID independent.
type CronTallyValue struct {
	Version int                       `json:"version"`
	Groups  map[string]CronTallyEntry `json:"groups"`
}

// ErrCronTallyConflict rejects unions of different valid histories for one group.
var ErrCronTallyConflict = errors.New("cron tally conflict")

func cronTallyError(format string, args ...any) error {
	return fmt.Errorf("%w: cron tally: %s", metadata.ErrInvalidValue, fmt.Sprintf(format, args...))
}

// DecodeCronTallies reads supported values without passing integers through
// floating point. Unreadable reserved values remain opaque.
func DecodeCronTallies(document JSONBlob) (map[string]CronTallyValue, error) {
	values, _, err := decodeCronTallies(document)
	return values, err
}

// decodeCronTallies separates readable daemon records from occupied legacy keys.
func decodeCronTallies(document JSONBlob) (map[string]CronTallyValue, map[string]bool, error) {
	fields, err := cronTallyMetadataFields(document)
	if err != nil {
		return nil, nil, err
	}
	values := make(map[string]CronTallyValue)
	occupied := make(map[string]bool)
	for key, raw := range fields {
		if !strings.HasPrefix(key, CronTallyPrefix) {
			continue
		}
		value, err := decodeCronTallyValue(key, raw)
		id := strings.TrimPrefix(key, CronTallyPrefix)
		if err != nil {
			occupied[id] = true
			continue
		}
		values[id] = value
	}
	return values, occupied, nil
}

func cronTallyMetadataFields(document JSONBlob) (map[string]jsontext.Value, error) {
	if document == "" || strings.TrimSpace(string(document)) == "null" {
		return map[string]jsontext.Value{}, nil
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal([]byte(document), &fields, jsontext.AllowDuplicateNames(true)); err != nil {
		return nil, cronTallyError("invalid metadata object: %v", err)
	}
	if fields == nil {
		return nil, cronTallyError("expected an object")
	}
	return fields, nil
}

// cronTallyObject also rejects duplicate members through json/v2's default.
func cronTallyObject(raw jsontext.Value, required ...string) (map[string]jsontext.Value, error) {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.TrimSpace(raw)[0] != '{' {
		return nil, cronTallyError("expected an object")
	}
	fields := map[string]jsontext.Value{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, cronTallyError("invalid object: %v", err)
	}
	if len(required) == 0 {
		return fields, nil
	}
	if len(fields) != len(required) {
		return nil, cronTallyError("missing or unknown member")
	}
	for _, name := range required {
		if _, ok := fields[name]; !ok {
			return nil, cronTallyError("missing %s", name)
		}
	}
	return fields, nil
}

func decodeCronTallyValue(key string, raw jsontext.Value) (CronTallyValue, error) {
	groupUID := strings.TrimPrefix(key, CronTallyPrefix)
	if !strings.HasPrefix(key, CronTallyPrefix) || !cronUID(groupUID) {
		return CronTallyValue{}, cronTallyError("invalid reserved key %q", key)
	}
	fields, err := cronTallyObject(raw, "version", "groups")
	if err != nil {
		return CronTallyValue{}, err
	}
	if string(fields["version"]) != "1" {
		return CronTallyValue{}, cronTallyError("unsupported version")
	}
	groups, err := cronTallyObject(fields["groups"])
	if err != nil || len(groups) == 0 {
		return CronTallyValue{}, cronTallyError("groups must be a nonempty object")
	}
	value := CronTallyValue{Version: 1, Groups: make(map[string]CronTallyEntry, len(groups))}
	for kind, raw := range groups {
		if kind != "job" && kind != "workflow" {
			return CronTallyValue{}, cronTallyError("unknown kind %q", kind)
		}
		entry, err := decodeCronTallyEntry(kind, groupUID, raw)
		if err != nil {
			return CronTallyValue{}, err
		}
		value.Groups[kind] = entry
	}
	return value, nil
}

func decodeCronTallyEntry(kind, groupUID string, raw jsontext.Value) (CronTallyEntry, error) {
	fields, err := cronTallyObject(raw, "kind", "uid", "coverage_started_at", "last_pruned_at", "oldest_created_at", "newest_created_at", "counts")
	if err != nil {
		return CronTallyEntry{}, err
	}
	var entry CronTallyEntry
	if err := json.Unmarshal(raw, &entry, json.RejectUnknownMembers(true)); err != nil {
		return CronTallyEntry{}, cronTallyError("invalid entry: %v", err)
	}
	if entry.Kind != kind || entry.UID != groupUID {
		return CronTallyEntry{}, cronTallyError("entry identity differs from container")
	}
	counts, err := cronTallyObject(fields["counts"], "succeeded", "failed", "cancelled", "unknown")
	if err != nil {
		return CronTallyEntry{}, err
	}
	positive := false
	for _, raw := range counts {
		literal := string(raw)
		for _, c := range literal {
			if c < '0' || c > '9' {
				return CronTallyEntry{}, cronTallyError("count must be a nonnegative int64 integer")
			}
		}
		n, err := strconv.ParseInt(literal, 10, 64)
		if err != nil || n < 0 {
			return CronTallyEntry{}, cronTallyError("count must be a nonnegative int64 integer")
		}
		positive = positive || n > 0
	}
	if !positive {
		return CronTallyEntry{}, cronTallyError("entry must contain a recorded prune")
	}
	for _, name := range []string{"coverage_started_at", "last_pruned_at", "oldest_created_at", "newest_created_at"} {
		if string(fields[name]) == "null" {
			return CronTallyEntry{}, cronTallyError("missing or invalid timestamp")
		}
	}
	for _, at := range []time.Time{entry.CoverageStartedAt, entry.LastPrunedAt, entry.OldestCreatedAt, entry.NewestCreatedAt} {
		if at.Year() < 0 || at.Year() > 9999 || at.UTC().Year() < 0 || at.UTC().Year() > 9999 {
			return CronTallyEntry{}, cronTallyError("missing or invalid timestamp")
		}
	}
	if entry.CoverageStartedAt.After(entry.LastPrunedAt) || entry.OldestCreatedAt.After(entry.NewestCreatedAt) {
		return CronTallyEntry{}, cronTallyError("inverted timestamp range")
	}
	entry.CoverageStartedAt = entry.CoverageStartedAt.UTC()
	entry.LastPrunedAt = entry.LastPrunedAt.UTC()
	entry.OldestCreatedAt = entry.OldestCreatedAt.UTC()
	entry.NewestCreatedAt = entry.NewestCreatedAt.UTC()
	return entry, nil
}

// ClearedNullCronTallyKeys returns explicitly removed reserved keys that held
// JSON null. They occupy a prune group, so their removal needs a replayable
// diff even though the ordinary metadata diff treats null as absence.
func ClearedNullCronTallyKeys(document JSONBlob, patch map[string]jsontext.Value) ([]string, error) {
	var fields map[string]jsontext.Value
	var keys []string
	for key, next := range patch {
		if !strings.HasPrefix(key, CronTallyPrefix) || string(next) != "null" {
			continue
		}
		if fields == nil {
			var err error
			fields, err = cronTallyMetadataFields(document)
			if err != nil {
				return nil, err
			}
		}
		if string(fields[key]) == "null" {
			keys = append(keys, key)
		}
	}
	return keys, nil
}

// ValidatePublicCronTallyPatch allows deletion only of an occupied ordinary key.
// The caller holds the project write transaction while reading and applying it.
func ValidatePublicCronTallyPatch(document JSONBlob, patch map[string]jsontext.Value) error {
	fields, err := cronTallyMetadataFields(document)
	if err != nil {
		return err
	}
	for key, next := range patch {
		if !strings.HasPrefix(key, CronTallyPrefix) {
			continue
		}
		old, exists := fields[key]
		if exists && string(next) == "null" && !isNewerCronTally(key, old) {
			if _, err := decodeCronTallyValue(key, old); err != nil {
				continue
			}
		}
		return cronTallyError("%q is reserved for internal pruning/lifecycle writes", key)
	}
	return nil
}

// ValidateProjectCronTallyPatch restricts cleanup to the project authority.
// A spoke cannot send its deletion through downstream ingest.
func ValidateProjectCronTallyPatch(ctx context.Context, tx Transaction, projectID int64, document JSONBlob, patch map[string]jsontext.Value) error {
	if err := ValidatePublicCronTallyPatch(document, patch); err != nil {
		return err
	}
	for key := range patch {
		if !strings.HasPrefix(key, CronTallyPrefix) {
			continue
		}
		var replica bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1 AND role=$2 AND enabled=1)`, projectID, FederationRoleSpoke).Scan(&replica); err != nil {
			return err
		}
		if replica {
			return cronTallyError("remove the key on the project authority, not on a replica")
		}
		break
	}
	return nil
}

// Identify the envelope without interpreting any fields from the newer schema.
func isNewerCronTally(key string, raw jsontext.Value) bool {
	if !strings.HasPrefix(key, CronTallyPrefix) || !cronUID(strings.TrimPrefix(key, CronTallyPrefix)) {
		return false
	}
	fields, err := cronTallyObject(raw)
	if err != nil {
		return false
	}
	groups := bytes.TrimSpace(fields["groups"])
	if len(groups) == 0 || groups[0] != '{' {
		return false
	}
	var version uint64
	return json.Unmarshal(fields["version"], &version) == nil && version > 1
}

// ValidateCronTallyEvent validates data only. Direction/grant checks belong at
// the authenticated ingest boundary, after accepted duplicate detection.
func ValidateCronTallyEvent(event RemoteEvent) error {
	if event.Type != "project.metadata_updated" && event.Type != "project.federation_enabled" {
		return nil
	}
	payload, err := cronTallyObject(event.Payload)
	if err != nil {
		return err
	}
	if event.Type == "project.federation_enabled" {
		_, err := DecodeCronTallies(JSONBlob(payload["metadata"]))
		return err
	}
	if len(payload["diff"]) == 0 {
		return nil
	}
	diff, err := cronTallyObject(payload["diff"])
	if err != nil {
		return err
	}
	for key, raw := range diff {
		if !strings.HasPrefix(key, CronTallyPrefix) {
			continue
		}
		if _, err := cronTallyObject(raw, "from", "to"); err != nil {
			return err
		}
	}
	return nil
}

// MergeCronTallyMetadata protects the source before a project merge removes it.
func MergeCronTallyMetadata(target, source JSONBlob) (map[string]jsontext.Value, error) {
	fields, err := cronTallyMetadataFields(source)
	if err != nil {
		return nil, err
	}
	for key, raw := range fields {
		if isNewerCronTally(key, raw) {
			return nil, fmt.Errorf("%w: %q uses an unsupported tally version", ErrCronTallyConflict, key)
		}
	}
	return mergeCronTallyMetadata(target, source)
}

// A tally union combines disjoint identities and equal histories only.
func mergeCronTallyMetadata(target, source JSONBlob) (map[string]jsontext.Value, error) {
	destination, occupied, err := decodeCronTallies(target)
	if err != nil {
		return nil, err
	}
	incoming, err := DecodeCronTallies(source)
	if err != nil {
		return nil, err
	}
	patch := map[string]jsontext.Value{}
	for groupUID, value := range incoming {
		if occupied[groupUID] {
			return nil, fmt.Errorf("%w: tally key occupied for %s", ErrCronTallyConflict, groupUID)
		}
		current, found := destination[groupUID]
		changed := !found
		if !found {
			current = CronTallyValue{Version: 1, Groups: map[string]CronTallyEntry{}}
		}
		for kind, next := range value.Groups {
			previous, found := current.Groups[kind]
			if found && !sameCronTallyEntry(previous, next) {
				return nil, fmt.Errorf("%w: conflicting %s history for %s", ErrCronTallyConflict, kind, groupUID)
			}
			if !found {
				current.Groups[kind] = next
				changed = true
			}
		}
		if changed {
			raw, err := json.Marshal(current, json.Deterministic(true))
			if err != nil {
				return nil, err
			}
			patch[CronTallyPrefix+groupUID] = raw
		}
	}
	return patch, nil
}

// CronTallyAdoptionPatch plans corrections after replaying accepted events for
// one project. Reassert a root value if either metadata fold would change it.
func CronTallyAdoptionPatch(current JSONBlob, events []RemoteEvent) (map[string]jsontext.Value, error) {
	if _, err := cronTallyMetadataFields(current); err != nil {
		return nil, err
	}
	patch := map[string]jsontext.Value{}
	var replay, legacyReplay jsontext.Value
	ordered := append([]RemoteEvent(nil), events...)
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		return compareClock(FoldClock{HLCPhysicalMS: a.HLCPhysicalMS, HLCCounter: a.HLCCounter, OriginInstanceUID: a.OriginInstanceUID, EventUID: a.EventUID}, FoldClock{HLCPhysicalMS: b.HLCPhysicalMS, HLCCounter: b.HLCCounter, OriginInstanceUID: b.OriginInstanceUID, EventUID: b.EventUID}) < 0
	})
	for _, event := range ordered {
		incoming, touched, err := cronTallyEventMetadata(event)
		if err != nil {
			return nil, err
		}
		if !touched {
			continue
		}
		if replay == nil {
			replay = jsontext.Value(current)
			legacyReplay = replay
		}
		payload := PayloadMap(event.Payload)
		if event.Type == "project.federation_enabled" {
			replay = payload["metadata"]
			legacyReplay = replay
		} else {
			replay = applyProjectMetadataDiff(replay, payload["diff"])
			legacyReplay = applyMetadataDiff(legacyReplay, payload["diff"])
		}
		// Refuse totals this daemon cannot interpret before the batch is
		// acknowledged, as a project merge does.
		additions, err := MergeCronTallyMetadata(current, incoming)
		if err != nil {
			return nil, err
		}
		maps.Copy(patch, additions)
		encoded, err := ApplyMetadataPatch(jsontext.Value(current), additions)
		if err != nil {
			return nil, err
		}
		current = JSONBlob(encoded)
	}
	if replay == nil {
		return patch, nil
	}
	root, err := cronTallyMetadataFields(current)
	if err != nil {
		return nil, err
	}
	modern := PayloadMap(replay)
	legacy := PayloadMap(legacyReplay)
	for key, value := range root {
		if !strings.HasPrefix(key, CronTallyPrefix) {
			continue
		}
		if _, err := decodeCronTallyValue(key, value); err != nil && !isNewerCronTally(key, value) {
			continue
		}
		if !jsonRawEqual(modern[key], value) || !jsonRawEqual(legacy[key], value) {
			patch[key] = value
		}
	}
	return patch, nil
}

func sameCronTallyEntry(a, b CronTallyEntry) bool {
	return a.Kind == b.Kind && a.UID == b.UID && a.Counts == b.Counts && a.CoverageStartedAt.Equal(b.CoverageStartedAt) && a.LastPrunedAt.Equal(b.LastPrunedAt) && a.OldestCreatedAt.Equal(b.OldestCreatedAt) && a.NewestCreatedAt.Equal(b.NewestCreatedAt)
}

// PreserveCronTallies keeps current root tally values, including recognizable
// newer versions, while ordinary metadata refolds from event history.
func PreserveCronTallies(current, folded JSONBlob) (JSONBlob, error) {
	local, err := cronTallyMetadataFields(current)
	if err != nil {
		return "", err
	}
	merged, err := cronTallyMetadataFields(folded)
	if err != nil {
		return "", err
	}
	for key, value := range merged {
		if _, err := decodeCronTallyValue(key, value); err == nil {
			delete(merged, key)
		}
	}
	for key, value := range local {
		if _, err := decodeCronTallyValue(key, value); err == nil || isNewerCronTally(key, value) {
			merged[key] = value
		}
	}
	raw, err := json.Marshal(merged, json.Deterministic(true))
	return JSONBlob(raw), err
}
