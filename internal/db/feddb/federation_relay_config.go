package feddb

import (
	"encoding/json/v2"
	"errors"
	"strings"

	"go.kenn.io/kata/internal/db"
)

// DecodeRelayBindingConfig parses and validates retained binding configuration.
func DecodeRelayBindingConfig(raw *string) (*db.RelayBindingConfig, error) {
	if raw == nil {
		return nil, nil
	}
	var config db.RelayBindingConfig
	if err := json.Unmarshal([]byte(*raw), &config, json.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}
	return &config, nil
}

// CheckRelayBindingUpdate prevents a legacy control write from changing the
// negotiated peer or installing unchecked relay state. Dedicated setup/reset
// paths own configuration; normal cursor updates retain the stored value.
func CheckRelayBindingUpdate(previous *db.FederationBinding, next db.FederationBinding) error {
	if next.RelayConfig != nil {
		if previous == nil {
			return errors.New("relay configuration requires negotiated setup")
		}
		stored, err := json.Marshal(previous.RelayConfig)
		if err != nil {
			return err
		}
		provided, err := json.Marshal(next.RelayConfig)
		if err != nil {
			return err
		}
		if string(stored) != string(provided) {
			return errors.New("relay configuration requires negotiated setup")
		}
	}
	if previous != nil && previous.RelayConfig != nil && (previous.Role != next.Role || previous.HubURL != next.HubURL || previous.HubProjectID != next.HubProjectID || previous.HubProjectUID != next.HubProjectUID || previous.Actor != strings.TrimSpace(next.Actor) || previous.AllowInsecure != next.AllowInsecure) {
		return errors.New("negotiated relay upstream cannot change through a generic binding update")
	}
	return nil
}

// EncodeRelayBindingConfig validates and serializes the retained relay binding configuration.
func EncodeRelayBindingConfig(config *db.RelayBindingConfig) (*string, error) {
	if config == nil {
		return nil, nil
	}
	raw, err := json.Marshal(config)
	if err != nil {
		return nil, err
	}
	value := string(raw)
	return &value, nil
}
