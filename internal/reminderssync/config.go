package reminderssync

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kata/internal/db"
)

// ValidateID accepts the opaque identifiers emitted by EventKit. They are
// mapping identities; EventKit remains the authority for the native value.
func ValidateID(id string) error {
	if !utf8.ValidString(id) || strings.ContainsRune(id, 0) || strings.TrimSpace(id) != id || id == "" || len(id) > 512 || strings.IndexFunc(id, unicode.IsControl) >= 0 {
		return fmt.Errorf("reminders identity must be a plain list or reminder ID")
	}
	return nil
}

func normalizeConfig(c Config) (Config, error) {
	if err := ValidateID(c.ListID); err != nil {
		return c, err
	}
	if c.StatusSync == "" {
		c.StatusSync = "one-way"
	}
	if c.StatusSync != "one-way" && c.StatusSync != "two-way" {
		return c, fmt.Errorf("reminders status_sync must be one-way or two-way")
	}
	cutoff, err := ParseSince(c.Since)
	if err != nil {
		return c, err
	}
	if cutoff == nil {
		c.Since = ""
	} else {
		c.Since = cutoff.Format(time.RFC3339)
	}
	if c.TitlePrefix == nil {
		c.TitlePrefix = new(true)
	}
	return c, nil
}

// ParseSince accepts a UTC date or whole-second RFC3339 timestamp.
func ParseSince(value string) (*time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	if strings.IndexFunc(value, unicode.IsControl) >= 0 || strings.ContainsAny(value, ".,") {
		return nil, fmt.Errorf("reminders sync since must be YYYY-MM-DD or RFC3339 with whole seconds")
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		parsed, err = time.Parse(time.DateOnly, value)
	}
	if err != nil || parsed.Year() < 1 || parsed.Year() > 9999 {
		return nil, fmt.Errorf("reminders sync since must be YYYY-MM-DD or RFC3339 with whole seconds")
	}
	parsed = parsed.UTC().Truncate(time.Second)
	return &parsed, nil
}

// EncodeConfig validates and serializes public operator settings.
func EncodeConfig(c Config) (jsontext.Value, error) {
	c, err := normalizeConfig(c)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(c, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("cannot encode Reminders config")
	}
	return raw, nil
}

// DecodeConfig validates public settings while excluding private worker state.
func DecodeConfig(raw jsontext.Value) (Config, error) {
	public, err := db.PublicIssueSyncConfig(raw)
	if err != nil {
		return Config{}, fmt.Errorf("invalid Reminders binding config")
	}
	var c Config
	if err := json.Unmarshal(public, &c, json.RejectUnknownMembers(true)); err != nil {
		return Config{}, fmt.Errorf("invalid Reminders binding config")
	}
	return normalizeConfig(c)
}

// ReminderVersion checkpoints source content separately from completion state.
// A status-only change therefore never ages local title/body edits.
type ReminderVersion struct {
	Hash      string    `json:"hash"`
	FirstSeen time.Time `json:"first_seen"`
	Version   time.Time `json:"version"`
}

// Checkpoint is private provider state stored in the existing binding JSON.
type Checkpoint struct {
	Versions  map[string]ReminderVersion `json:"versions"`
	Published map[string]int64           `json:"published_content_revisions,omitempty"`
}

// DecodeCheckpoint validates the bounded private checkpoint container.
func DecodeCheckpoint(raw jsontext.Value) (Checkpoint, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return Checkpoint{}, fmt.Errorf("invalid Reminders checkpoint container")
	}
	cp := Checkpoint{Versions: map[string]ReminderVersion{}}
	if value, ok := fields[checkpointKey]; ok {
		if len(value) > maxCheckpointBytes || !strings.HasPrefix(strings.TrimSpace(string(value)), "{") || json.Unmarshal(value, &cp, json.RejectUnknownMembers(true)) != nil {
			return cp, fmt.Errorf("invalid Reminders checkpoint")
		}
	}
	if cp.Versions == nil {
		cp.Versions = map[string]ReminderVersion{}
	}
	if len(cp.Versions) > maxReminders {
		return cp, fmt.Errorf("reminders checkpoint exceeds %d reminders", maxReminders)
	}
	if len(cp.Published) > maxReminders {
		return cp, fmt.Errorf("too many published Reminders revisions")
	}
	for externalID, revision := range cp.Published {
		if _, err := mappingReminderID(externalID); err != nil || revision < 0 {
			return cp, fmt.Errorf("invalid published Reminders revision")
		}
	}
	for id, version := range cp.Versions {
		if ValidateID(id) != nil || len(version.Hash) != sha256.Size*2 || !validTime(version.FirstSeen) || !validTime(version.Version) || version.Version.Before(version.FirstSeen) {
			return cp, fmt.Errorf("invalid Reminders reminder version")
		}
	}
	return cp, nil
}

// WithCheckpoint adds a size-bounded private checkpoint without changing
// public binding settings.
func WithCheckpoint(raw jsontext.Value, cp Checkpoint) (jsontext.Value, error) {
	value, err := json.Marshal(cp, json.Deterministic(true))
	if err != nil || len(value) > maxCheckpointBytes {
		return nil, fmt.Errorf("reminders checkpoint exceeds 2 MiB")
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("invalid Reminders binding config")
	}
	fields[checkpointKey] = value
	return json.Marshal(fields, json.Deterministic(true))
}

func validTime(value time.Time) bool {
	return !value.IsZero() && value.Year() >= 1 && value.Year() <= 9999
}

func reminderContentHash(r Reminder) (string, error) {
	content := r
	content.Completed = false
	content.UpdatedAt = nil
	content.observedAt = time.Time{}
	raw, err := json.Marshal(content, json.Deterministic(true))
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:]), nil
}
