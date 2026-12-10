package gitlabsync

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/db"
)

// ParentRescanInterval bounds how stale a relationship-only parent change can
// get. GitLab does not advance a child's updated_at for hierarchy edits.
const ParentRescanInterval = 24 * time.Hour

// Checkpoint is GitLab's private provider state inside the binding config.
type Checkpoint struct {
	ParentsReconciledAt *time.Time `json:"parents_reconciled_at,omitempty"`
}

func decodeCheckpoint(raw jsontext.Value) (Checkpoint, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return Checkpoint{}, fmt.Errorf("invalid GitLab sync config container")
	}
	var cp Checkpoint
	value, ok := fields[db.IssueSyncProviderCheckpointKey]
	if !ok {
		return cp, nil
	}
	if err := json.Unmarshal(value, &cp, json.RejectUnknownMembers(true)); err != nil {
		// A malformed checkpoint only forces a rescan; it never blocks sync.
		return Checkpoint{}, nil //nolint:nilerr // recovery is a full parent rescan
	}
	return cp, nil
}

func withCheckpoint(raw jsontext.Value, cp Checkpoint) (jsontext.Value, error) {
	value, err := json.Marshal(cp, json.Deterministic(true))
	if err != nil {
		return nil, err
	}
	var fields map[string]jsontext.Value
	if err = json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("invalid GitLab sync config container")
	}
	fields[db.IssueSyncProviderCheckpointKey] = value
	return json.Marshal(fields, json.Deterministic(true))
}
