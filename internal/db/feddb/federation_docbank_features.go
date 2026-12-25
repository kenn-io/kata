package feddb

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
)

// DocbankOriginEventFeature identifies absolute Docbank reference origins.
const DocbankOriginEventFeature = "docbank_origin_v1"

func payloadHasDocbankOrigin(kind, payload string) (bool, error) {
	features, err := PayloadRequiredFeatures(kind, payload)
	return slices.Contains(strings.Split(features, ","), DocbankOriginEventFeature), err
}

func payloadDocbankOriginFeature(kind, payload string) (string, error) {
	if kind != "projection.issue" && !strings.HasPrefix(kind, "issue.") {
		return "", nil
	}
	if payload == "" {
		payload = "{}"
	}
	var body map[string]jsontext.Value
	if err := json.Unmarshal([]byte(payload), &body); err != nil {
		return "", err
	}
	origin, err := docbankOriginFromBody(kind, body)
	if err != nil {
		return "", fmt.Errorf("%w: %v", db.ErrFederationIngestValidation, err)
	}
	if origin {
		return DocbankOriginEventFeature, nil
	}
	return "", nil
}

func docbankOriginFromBody(kind string, body map[string]jsontext.Value) (bool, error) {
	if kind != "projection.issue" && !strings.HasPrefix(kind, "issue.") {
		return false, nil
	}
	var fields struct {
		Metadata map[string]jsontext.Value `json:"metadata"`
		Diff     map[string]struct {
			From jsontext.Value `json:"from"`
			To   jsontext.Value `json:"to"`
		} `json:"diff"`
		Evidence []struct {
			Type       string         `json:"type"`
			Attachment jsontext.Value `json:"attachment"`
		} `json:"evidence"`
	}
	for key, target := range map[string]any{"metadata": &fields.Metadata, "diff": &fields.Diff, "evidence": &fields.Evidence} {
		if raw := body[key]; len(raw) > 0 {
			if err := json.Unmarshal(raw, target); err != nil {
				return false, err
			}
		}
	}
	for key, value := range fields.Metadata {
		if strings.HasPrefix(key, metadata.AttachmentPrefix) && docbankOriginReference(value) {
			return true, nil
		}
	}
	for key, value := range fields.Diff {
		if strings.HasPrefix(key, metadata.AttachmentPrefix) && (docbankOriginReference(value.From) || docbankOriginReference(value.To)) {
			return true, nil
		}
	}
	for _, evidence := range fields.Evidence {
		if evidence.Type == "attachment" && docbankOriginReference(evidence.Attachment) {
			return true, nil
		}
	}
	// Moves carry one issue projection; do not recursively classify arbitrary
	// user metadata or text as a transport document.
	if kind == "issue.moved" && len(body["snapshot"]) > 0 {
		return payloadHasDocbankOrigin("projection.issue", string(body["snapshot"]))
	}
	return false, nil
}

func docbankOriginReference(raw jsontext.Value) bool {
	var ref struct {
		Origin string `json:"origin"`
	}
	return json.Unmarshal(raw, &ref) == nil && ref.Origin != ""
}

// RelayBatchRequiredFeatures identifies formats used by a relay batch.
func RelayBatchRequiredFeatures(batch db.RelayBatch) (string, error) {
	if batch.Stream == db.RelayStreamReceipt {
		for _, envelope := range batch.Envelopes {
			if strings.Contains(envelope.SourceUID, ":") {
				return RelayReceiptRevisionFeature, nil
			}
		}
		return "", nil
	}
	if batch.Stream != db.RelayStreamEvent {
		return "", nil
	}
	var required string
	for _, envelope := range batch.Envelopes {
		event, err := db.DecodeRelaySourceEvent(envelope.Body)
		if err != nil {
			return "", err
		}
		features, err := relayPayloadFeatures(event.Type, string(event.Payload))
		if err != nil {
			return "", err
		}
		required = MergeEventFeatures(required, features)
	}
	return required, nil
}

// RelayResetRequiredFeatures covers both original history and current-state
// source records, including a retained checkpoint prepared before this request.
func RelayResetRequiredFeatures(snapshot db.RootResetSnapshot) (string, error) {
	var required string
	err := eachResetSourceEvent(snapshot, func(event db.RemoteEvent) error {
		features, err := relayPayloadFeatures(event.Type, string(event.Payload))
		required = MergeEventFeatures(required, features)
		return err
	})
	if err != nil {
		return "", err
	}
	return required, nil
}

// eachResetSourceEvent visits every source record a reset snapshot carries,
// both original history and current-state records.
func eachResetSourceEvent(snapshot db.RootResetSnapshot, visit func(db.RemoteEvent) error) error {
	for _, section := range [][]byte{snapshot.Events, snapshot.Entities} {
		if len(section) == 0 || string(section) == "null" {
			continue
		}
		var bodies [][]byte
		if err := json.Unmarshal(section, &bodies); err != nil {
			return err
		}
		for _, body := range bodies {
			event, err := db.DecodeRelaySourceEvent(body)
			if err != nil {
				return err
			}
			if err := visit(event); err != nil {
				return err
			}
		}
	}
	return nil
}
