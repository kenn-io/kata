package db

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/metadata"
)

// ApplyMetadataPatch merges patch keys into an existing metadata object.
// JSON null removes a key; an empty or null current value is treated as {}.
func ApplyMetadataPatch(current jsontext.Value, patch map[string]jsontext.Value) (jsontext.Value, error) {
	var values map[string]jsontext.Value
	if len(current) > 0 && string(current) != "null" {
		if err := json.Unmarshal(current, &values); err != nil {
			return nil, fmt.Errorf("unmarshal current metadata: %w", err)
		}
	}
	if values == nil {
		values = make(map[string]jsontext.Value)
	}
	for key, value := range patch {
		if string(value) == "null" {
			delete(values, key)
			continue
		}
		values[key] = value
	}
	result, err := json.Marshal(values)
	if err != nil {
		return nil, fmt.Errorf("marshal new metadata: %w", err)
	}
	return result, nil
}

// CheckMetadataPatchGuard compares one guard with the current metadata blob.
// Callers must invoke it after reading the row inside the same transaction as
// the subsequent write. A nil guard leaves the patch unconditional.
func CheckMetadataPatchGuard(current jsontext.Value, patch map[string]jsontext.Value, guard *MetadataPatchGuard) error {
	if guard == nil {
		return nil
	}
	if strings.TrimSpace(guard.Key) == "" {
		return errors.New("metadata guard key must not be empty")
	}
	if _, ok := patch[guard.Key]; !ok {
		return fmt.Errorf("metadata guard key %q is not patched", guard.Key)
	}
	hasValue := len(guard.IfValue) > 0
	if hasValue == guard.IfAbsent {
		return errors.New("metadata guard must set exactly one of if_value or if_absent")
	}
	if hasValue && strings.TrimSpace(string(guard.IfValue)) == "null" {
		return errors.New("metadata guard if_value must not be null")
	}

	var values map[string]jsontext.Value
	if len(current) > 0 && string(current) != "null" {
		if err := json.Unmarshal(current, &values); err != nil {
			return fmt.Errorf("unmarshal current metadata for guard: %w", err)
		}
	}
	value, present := values[guard.Key]
	if present && string(value) == "null" {
		present = false
	}
	if guard.IfAbsent {
		if present {
			return &MetadataGuardConflictError{Key: guard.Key}
		}
		return nil
	}
	if !present || !bytes.Equal(metadata.NormalizeJSON(value), metadata.NormalizeJSON(guard.IfValue)) {
		return &MetadataGuardConflictError{Key: guard.Key}
	}
	return nil
}

// checklistMergeByItemID marks a change that replay applies item by item.
// Unmarked checklist changes, from older builds, replace the whole list.
const checklistMergeByItemID = "item_id"

type metadataKeyDiffPayload struct {
	From  jsontext.Value `json:"from"`
	To    jsontext.Value `json:"to"`
	Merge string         `json:"merge,omitempty"`
}

type issueMetadataUpdatePayload struct {
	Diff        map[string]metadataKeyDiffPayload `json:"diff"`
	RevisionNew int64                             `json:"revision_new"`
	UpdatedAt   string                            `json:"updated_at"`
}

// MarshalIssueMetadataUpdatePayload encodes a replayable issue metadata change.
func MarshalIssueMetadataUpdatePayload(
	diff map[string]metadata.KeyDiff,
	revision int64,
	updatedAt string,
) ([]byte, error) {
	payloadDiff := make(map[string]metadataKeyDiffPayload, len(diff))
	for key, value := range diff {
		payloadDiff[key] = metadataKeyDiffPayload{From: value.From, To: value.To, Merge: issueMetadataMerge(key)}
	}
	return json.Marshal(issueMetadataUpdatePayload{
		Diff: payloadDiff, RevisionNew: revision, UpdatedAt: updatedAt,
	})
}

func issueMetadataMerge(key string) string {
	if metadata.IssueRegistry[key].Type == metadata.TypeChecklist {
		return checklistMergeByItemID
	}
	return ""
}
