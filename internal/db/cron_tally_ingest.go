package db

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
)

// cronTallyEventMetadata extracts reserved values from accepted adoption events.
// Both diff sides have already passed ingress validation before duplicate detection.
func cronTallyEventMetadata(event RemoteEvent) (JSONBlob, bool, error) {
	fields := map[string]jsontext.Value{}
	touched := false
	for key, raw := range cronTallyEventFields(event) {
		if !strings.HasPrefix(key, CronTallyPrefix) {
			continue
		}
		touched = true
		if event.Type == "project.metadata_updated" {
			raw = PayloadMap(raw)["to"]
		}
		if string(raw) != "null" {
			fields[key] = raw
		}
	}
	raw, err := json.Marshal(fields, json.Deterministic(true))
	return JSONBlob(raw), touched, err
}

// cronTallyEventFields selects the carrier already validated at ingress.
func cronTallyEventFields(event RemoteEvent) map[string]jsontext.Value {
	field := "diff"
	if event.Type == "project.federation_enabled" {
		field = "metadata"
	} else if event.Type != "project.metadata_updated" {
		return nil
	}
	return PayloadMap(PayloadMap(event.Payload)[field])
}

// ValidateCronTallyDownstreamEvent limits fresh tally writes to root authority
// and bounded adoption. Callers acknowledge exact duplicates first.
func ValidateCronTallyDownstreamEvent(event RemoteEvent, allowAdoption bool) error {
	if allowAdoption {
		return nil
	}
	for key := range cronTallyEventFields(event) {
		if strings.HasPrefix(key, CronTallyPrefix) {
			return fmt.Errorf("%w: pruning tallies require root authority or a bounded adoption grant", ErrFederationIngestValidation)
		}
	}
	return nil
}
