package cron

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
)

// RequiresJobDefineGrant is the single decision both the REST and federation
// write paths use. lifecycle reports a rename, archive, or restoration, which a
// document comparison cannot see and which never counts as a pure pause.
func RequiresJobDefineGrant(old, next *JobDefinition, lifecycle bool) bool {
	if lifecycle && old != nil && next != nil && (old.Action.Kind == "execute" || next.Action.Kind == "execute") {
		return true
	}
	return RequiresDefineGrant(old, next)
}

// RequiresDefineGrant reports whether a job replacement needs execute-definition
// authority from the documents alone. Callers that can see the stored identity
// use RequiresJobDefineGrant.
func RequiresDefineGrant(old, next *JobDefinition) bool {
	if (old == nil || old.Action.Kind != "execute") && (next == nil || next.Action.Kind != "execute") {
		return false
	}
	if old != nil && next != nil && old.Enabled && !next.Enabled {
		paused := *old
		paused.Enabled = false
		// Compare JSON object members without changing opaque numeric values.
		a, errA := json.Marshal(paused, json.Deterministic(true), jsontext.ReorderRawObjects(true))
		b, errB := json.Marshal(next, json.Deterministic(true), jsontext.ReorderRawObjects(true))
		if errA == nil && errB == nil && bytes.Equal(a, b) {
			return false
		}
	}
	return true
}
