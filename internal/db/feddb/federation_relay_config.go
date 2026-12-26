package feddb

import (
	"encoding/json/v2"
	"errors"
	"strings"

	"go.kenn.io/kata/internal/db"
)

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
