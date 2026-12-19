package db

import (
	"encoding/json/v2"
	"slices"
	"strings"
)

// CronRunSkippedEventFeature identifies support for the skipped run status.
const CronRunSkippedEventFeature = "cron_run_skipped_v1"

// payloadCronRunSkippedFeature fences run observations and snapshots that
// carry the skipped status, which peers predating it cannot represent.
func payloadCronRunSkippedFeature(kind, payload string) (string, error) {
	if kind != "cron.run.observed" && kind != "cron.run.snapshot" {
		return "", nil
	}
	if payload == "" {
		payload = "{}"
	}
	var body struct {
		Status string `json:"status"`
	}
	// An unparsable payload names no feature; the run validators report it.
	if err := json.Unmarshal([]byte(payload), &body); err != nil {
		return "", nil
	}
	if body.Status == "skipped" {
		return CronRunSkippedEventFeature, nil
	}
	return "", nil
}

// relayPayloadFeatures keeps only the payload features a relay peer must
// advertise before it may receive a source event.
func relayPayloadFeatures(kind, payload string) (string, error) {
	features, err := PayloadRequiredFeatures(kind, payload)
	if err != nil {
		return "", err
	}
	var required string
	for _, feature := range []string{FileEvidenceResolverEventFeature, DocbankOriginEventFeature, CronRunSkippedEventFeature, CronRunSessionsEventFeature, CronRunSummaryV2Feature, CronWorkflowArgvEventFeature} {
		if slices.Contains(strings.Split(features, ","), feature) {
			required = MergeEventFeatures(required, feature)
		}
	}
	return required, nil
}
