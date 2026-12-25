package feddb

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/kata/internal/db"
)

// ValidateRelaySourceEventType rejects events whose effects cross a project's
// relay authorization boundary. Project moves must use the federated move
// protocol, which proves authority for both source and destination projects.
func ValidateRelaySourceEventType(eventType string) error {
	if eventType == "issue.moved" {
		return fmt.Errorf("%w: issue moves are not supported over relay", db.ErrFederationIngestValidation)
	}
	return nil
}

// RelayReceiptRevisionUID identifies a distinct signed receipt for an event.
func RelayReceiptRevisionUID(receipt db.AttributionReceipt) (string, error) {
	raw, err := json.Marshal(receipt)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return receipt.EventUID + ":" + hex.EncodeToString(digest[:]), nil
}

// ValidRelayReceiptSourceUID binds a receipt delivery to its signed proof.
func ValidRelayReceiptSourceUID(sourceUID string, receipt db.AttributionReceipt) bool {
	if sourceUID == receipt.EventUID {
		return true
	}
	revisionUID, err := RelayReceiptRevisionUID(receipt)
	return err == nil && sourceUID == revisionUID
}

// SealRelayEnvelope computes the immutable hop commitment.
func SealRelayEnvelope(envelope db.RelayEnvelope) (db.RelayEnvelope, error) {
	digest, err := db.RelayEnvelopeDigest(envelope)
	if err != nil {
		return db.RelayEnvelope{}, fmt.Errorf("%w: %v", db.ErrFederationIngestValidation, err)
	}
	envelope.Body = slices.Clone(envelope.Body)
	envelope.Path = slices.Clone(envelope.Path)
	envelope.Digest = digest
	return envelope, nil
}

// RelayProjectLookupError classifies a failed project row read inside a relay
// transaction. Only a missing or deleted project is a denial; a lock wait,
// serialization failure or cancelled context keeps its cause so the relay
// transaction helpers can retry or report it.
func RelayProjectLookupError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return db.ErrNotFound
	}
	return fmt.Errorf("relay project lookup: %w", err)
}

// ValidateRelayDownstreamPath checks a delivery pushed over a downstream
// enrollment. The root and every hub above the receiver reach it only over its
// upstream binding, so a downstream push carries only work that originated in
// the sender's subtree. A path naming the root or an upstream hub is forged.
// upstream is the receiver's own negotiated relay binding, or nil at the root.
func ValidateRelayDownstreamPath(authorityUID string, upstream *db.RelayBindingConfig, path []string) error {
	for _, instance := range path {
		if instance == authorityUID || (upstream != nil && slices.Contains(upstream.HubPath, instance)) {
			return fmt.Errorf("%w: downstream relay push names the root or an upstream hub", db.ErrFederationIngestValidation)
		}
	}
	return nil
}
