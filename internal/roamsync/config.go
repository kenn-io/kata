// Package roamsync delivers explicit Kata transitions to linked Roam todo blocks.
package roamsync

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/lazyre"
)

// Provider identifies the status-only Roam binding.
const Provider = "roam-research"

var blockUID = lazyre.New(`^[A-Za-z0-9_.-]{1,64}$`)

// ValidateUID accepts only a bare Roam block UID.
func ValidateUID(uid string) error {
	if !blockUID.MatchString(uid) {
		return errors.New("provide a bare Roam block UID of 1 to 64 letters, digits, dots, underscores or hyphens")
	}
	return nil
}

// Config is the non-secret destination recorded for comparison and display.
type Config struct {
	Graph      string `json:"graph"`
	Endpoint   string `json:"endpoint"`
	Transport  string `json:"transport"`
	StatusSync string `json:"status_sync"`
}

// Destination returns the daemon-authorized target, independent of any binding.
func Destination(pin config.RoamResearchSyncConfig) Config {
	return Config{Graph: pin.Graph, Endpoint: pin.Endpoint, Transport: pin.Transport, StatusSync: "outbound"}
}

// SourceKey scopes block identifiers to the configured graph.
func (c Config) SourceKey() string { return Provider + ":" + c.Graph }

// Encode encodes only the public fields of the binding.
func (c Config) Encode() (jsontext.Value, error) { return json.Marshal(c) }

// DecodeConfig refuses public settings this daemon cannot preserve on re-enable.
func DecodeConfig(raw jsontext.Value) (Config, error) {
	public, err := db.PublicIssueSyncConfig(raw)
	if err != nil {
		return Config{}, err
	}
	var stored Config
	if err := json.Unmarshal(public, &stored, json.RejectUnknownMembers(true)); err != nil {
		return Config{}, err
	}
	if stored.Graph == "" || stored.Endpoint == "" || (stored.Transport != "local" && stored.Transport != "mcp") || stored.StatusSync != "outbound" {
		return Config{}, errors.New("invalid Roam binding")
	}
	return stored, nil
}

// Matches checks all copies of the destination before looking up credentials.
func (c Config) Matches(b db.IssueSyncBinding) bool {
	stored, err := DecodeConfig(b.Config)
	return err == nil && b.Provider == Provider && b.SourceKey == c.SourceKey() && b.RemoteID == c.Graph && stored == c
}
