package db

import (
	"encoding/json/v2"
	"fmt"
)

// AliasRemovedPayload is the project.alias_removed event payload.
func AliasRemovedPayload(alias ProjectAlias, wasLast, force bool) (string, error) {
	payload, err := json.Marshal(struct {
		AliasIdentity string `json:"alias_identity"`
		AliasKind     string `json:"alias_kind"`
		WasLast       bool   `json:"was_last,omitzero"`
		Force         bool   `json:"force,omitzero"`
	}{AliasIdentity: alias.AliasIdentity, AliasKind: alias.AliasKind, WasLast: wasLast, Force: force})
	if err != nil {
		return "", fmt.Errorf("marshal project.alias_removed payload: %w", err)
	}
	return string(payload), nil
}

// AliasAttachedPayload is the project.alias_attached event payload.
func AliasAttachedPayload(alias ProjectAlias) (string, error) {
	payload, err := json.Marshal(struct {
		AliasIdentity string `json:"alias_identity"`
		AliasKind     string `json:"alias_kind"`
	}{AliasIdentity: alias.AliasIdentity, AliasKind: alias.AliasKind})
	if err != nil {
		return "", fmt.Errorf("marshal project.alias_attached payload: %w", err)
	}
	return string(payload), nil
}
